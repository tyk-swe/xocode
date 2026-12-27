package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/app/choices"
	"github.com/tyk-swe/xocode/internal/client"
	"github.com/tyk-swe/xocode/internal/domain"
)

func newThreadQueueCmd(st *rootState) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "queue",
		Short: "List and manage the queued messages of a thread",
	}
	cmd.AddCommand(
		newQueueListCmd(st),
		newQueueResumeCmd(st),
		newQueueStartCmd(st),
		newQueueMoveCmd(st),
		newQueueCancelCmd(st),
	)
	return cmd
}

type queuedEntry struct {
	RunID     domain.RunID     `json:"runId"`
	MessageID domain.MessageID `json:"messageId"`
	Held      bool             `json:"held"`
	Automatic bool             `json:"automatic,omitempty"`
	Text      string           `json:"text"`
}

func queuedEntries(proj domain.ThreadProjection) []queuedEntry {
	runs := proj.QueuedPrompts()
	entries := make([]queuedEntry, len(runs))
	for i, run := range runs {
		entries[i] = queuedEntry{RunID: run.ID, MessageID: run.UserMessageID, Held: run.QueueHeld, Automatic: run.IsAutomatic()}
		if at := slices.IndexFunc(proj.Messages, func(message domain.ConversationMessage) bool {
			return message.ID == run.UserMessageID
		}); at >= 0 {
			entries[i].Text = proj.Messages[at].Text
		}
	}
	return entries
}

func newQueueListCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:               "list <thread-id>",
		Short:             "List queued messages in the order they will run",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: st.completeThreadIDArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			return withResolved(cmd, st.withClient, args[0], resolveThreadProjection, func(ctx context.Context, a *client.Client, proj domain.ThreadProjection) error {
				return writeList(st, cmd, queuedEntries(proj), "No queued messages.", "RUN\tSTATE\tMESSAGE",
					func(w io.Writer, entry queuedEntry) {
						state := "waiting"
						if entry.Held {
							state = "held"
						}
						if entry.Automatic {
							state += " (notice)"
						}
						fmt.Fprintf(w, "%s\t%s\t%s\n", entry.RunID, state, truncateText(entry.Text, 70))
					})
			})
		},
	}
}

type queueWaitFlags struct {
	wait       bool
	outputOnly bool
	quiet      bool
}

func addQueueWaitFlags(cmd *cobra.Command, flags *queueWaitFlags) {
	cmd.Flags().BoolVar(&flags.wait, "wait", true, "Wait for queued runs to finish (pass --wait=false to return immediately)")
	cmd.Flags().BoolVar(&flags.outputOnly, "output-only", false, "Print only the final assistant reply to stdout")
	cmd.Flags().BoolVarP(&flags.quiet, "quiet", "q", false, "Suppress progress updates and status banners")
}

func newQueueResumeCmd(st *rootState) *cobra.Command {
	var flags queueWaitFlags
	cmd := &cobra.Command{
		Use:               "resume <thread-id>",
		Short:             "Release held messages and run them",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: st.completeThreadIDArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.runQueued(cmd, args[0], flags, func(before domain.ThreadProjection) (string, domain.Command, error) {
				tid := before.Thread.ID
				return fmt.Sprintf("Resumed the queue of thread %s", tid),
					choices.ResumeQueue(tid),
					nil
			})
		},
	}
	addQueueWaitFlags(cmd, &flags)
	return cmd
}

func newQueueStartCmd(st *rootState) *cobra.Command {
	var flags queueWaitFlags
	cmd := &cobra.Command{
		Use:               "start <thread-id> <run-id>",
		Short:             "Start this message now and resume the rest of the queue",
		Args:              cobra.ExactArgs(2),
		ValidArgsFunction: st.completeThreadIDArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.runQueued(cmd, args[0], flags, func(before domain.ThreadProjection) (string, domain.Command, error) {
				tid := before.Thread.ID
				runID, err := resolveRunID(before, args[1])
				if err != nil {
					return "", nil, err
				}
				return fmt.Sprintf("Started run %s on thread %s", runID, tid),
					choices.StartQueuedRun(tid, runID),
					nil
			})
		},
	}
	addQueueWaitFlags(cmd, &flags)
	return cmd
}

func newQueueMoveCmd(st *rootState) *cobra.Command {
	var before string
	cmd := &cobra.Command{
		Use:               "move <thread-id> <run-id>",
		Short:             "Move a queued message before another one, or to the end",
		Args:              cobra.ExactArgs(2),
		ValidArgsFunction: st.completeThreadIDArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.editQueue(cmd, args[0], func(proj domain.ThreadProjection) (string, domain.Command, error) {
				tid := proj.Thread.ID
				runID, err := resolveRunID(proj, args[1])
				if err != nil {
					return "", nil, err
				}
				var target *domain.RunID
				done := fmt.Sprintf("Moved run %s to the end of the queue", runID)
				if before != "" {
					beforeID, err := resolveRunID(proj, before)
					if err != nil {
						return "", nil, err
					}
					target = &beforeID
					done = fmt.Sprintf("Moved run %s before run %s", runID, beforeID)
				}
				return done, choices.MoveQueuedRun(tid, runID, target), nil
			})
		},
	}
	cmd.Flags().StringVar(&before, "before", "", "Queued run ID to move in front of (default: the end)")
	return cmd
}

func newQueueCancelCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:               "cancel <thread-id> <run-id>",
		Short:             "Remove a queued message",
		Args:              cobra.ExactArgs(2),
		ValidArgsFunction: st.completeThreadIDArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.editQueue(cmd, args[0], func(proj domain.ThreadProjection) (string, domain.Command, error) {
				tid := proj.Thread.ID
				runID, err := resolveRunID(proj, args[1])
				if err != nil {
					return "", nil, err
				}
				return fmt.Sprintf("Cancelled queued run %s", runID),
					choices.CancelQueuedRun(tid, runID),
					nil
			})
		},
	}
}

func (s *rootState) editQueue(
	cmd *cobra.Command,
	rawThreadID string,
	build func(domain.ThreadProjection) (string, domain.Command, error),
) error {
	return withResolved(cmd, s.withClient, rawThreadID, resolveThreadProjection, func(ctx context.Context, a *client.Client, proj domain.ThreadProjection) error {
		done, command, err := build(proj)
		if err != nil {
			return err
		}
		receipt, err := a.Submit(ctx, command)
		if err != nil {
			return err
		}
		return s.writeResult(cmd, map[string]any{"threadId": proj.Thread.ID, "receipt": receipt}, "%s\n", done)
	})
}

func (s *rootState) runQueued(
	cmd *cobra.Command,
	rawThreadID string,
	flags queueWaitFlags,
	build func(domain.ThreadProjection) (string, domain.Command, error),
) error {
	if err := validateWaitOutputFlags(s.asJSON, flags.wait, flags.outputOnly); err != nil {
		return err
	}
	return withResolved(cmd, s.withClient, rawThreadID, resolveThreadProjection, func(ctx context.Context, a *client.Client, before domain.ThreadProjection) error {
		threadID := before.Thread.ID
		initialSeen := snapshotSeenItems(before)
		started, command, err := build(before)
		if err != nil {
			return err
		}
		receipt, err := a.Submit(ctx, command)
		if err != nil {
			return err
		}
		out := cmd.OutOrStdout()
		if !s.asJSON && !flags.quiet && !flags.outputOnly {
			fmt.Fprintln(out, started)
		}
		if !flags.wait {
			if s.asJSON {
				return s.writeJSON(cmd, map[string]any{"threadId": threadID, "receipt": receipt})
			}
			return nil
		}
		drainErr := s.drainWatching(ctx, a, cmd.ErrOrStderr(), threadID, waitOutputOptions{
			quiet:       flags.quiet,
			outputOnly:  flags.outputOnly,
			initialSeen: initialSeen,
		})
		if pending, ok := errors.AsType[*InputRequiredError](drainErr); ok {
			if err := s.writeJSON(cmd, map[string]any{
				"status":   "needs_input",
				"threadId": threadID,
				"receipt":  receipt,
				"request":  pending.Request,
			}); err != nil {
				return err
			}
			return pending
		}
		after, err := loadProjection(context.WithoutCancel(ctx), a, threadID)
		if err != nil {
			return errors.Join(drainErr, err)
		}
		wanted := make(map[domain.RunID]bool)
		for _, run := range before.QueuedPrompts() {
			wanted[run.ID] = true
		}
		var ran, remaining []domain.Run
		for _, run := range after.Runs {
			if !wanted[run.ID] {
				continue
			}
			if run.Started() {
				ran = append(ran, run)
			} else {
				remaining = append(remaining, run)
			}
		}
		reported := append(waitedRuns(after, ran), remaining...)
		outcome := cmp.Or(drainErr, s.firstFailure(after, reported))
		if s.asJSON {
			payload := map[string]any{"threadId": threadID, "receipt": receipt, "runs": reported}
			if outcome != nil {
				payload["error"] = outcome.Error()
			}
			return errors.Join(s.writeJSON(cmd, payload), outcome)
		}
		if flags.outputOnly || flags.quiet {
			printAssistantRepliesOnly(out, after, reported)
			return outcome
		}
		printRunResults(out, after, reported)
		return outcome
	})
}
