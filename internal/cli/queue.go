package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/app"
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
	Text      string           `json:"text"`
}

func queuedEntries(proj domain.ThreadProjection) []queuedEntry {
	runs := proj.QueuedPrompts()
	entries := make([]queuedEntry, len(runs))
	for i, run := range runs {
		entries[i] = queuedEntry{RunID: run.ID, MessageID: run.UserMessageID, Held: run.QueueHeld}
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
		Use:   "list <thread-id>",
		Short: "List queued messages in the order they will run",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.withReader(cmd, func(ctx context.Context, a *app.App) error {
				proj, err := resolveThreadProjection(ctx, a, args[0])
				if err != nil {
					return err
				}
				return writeList(st, cmd, queuedEntries(proj), "No queued messages.", "RUN\tSTATE\tMESSAGE",
					func(w io.Writer, entry queuedEntry) {
						state := "waiting"
						if entry.Held {
							state = "held"
						}
						fmt.Fprintf(w, "%s\t%s\t%s\n", entry.RunID, state, truncateText(entry.Text, 70))
					})
			})
		},
	}
}

func newQueueResumeCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:   "resume <thread-id>",
		Short: "Release held messages and run them",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.runQueued(cmd, args[0], func(before domain.ThreadProjection) (string, domain.Command, func(domain.Run) bool, error) {
				tid := before.Thread.ID
				return fmt.Sprintf("Resumed the queue of thread %s", tid),
					domain.QueueResumeCommand{BaseCommand: newBaseCommand(tid, domain.CmdQueueResume)},
					func(domain.Run) bool { return true },
					nil
			})
		},
	}
}

func newQueueStartCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:   "start <thread-id> <run-id>",
		Short: "Run one queued message now and leave the others held",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.runQueued(cmd, args[0], func(before domain.ThreadProjection) (string, domain.Command, func(domain.Run) bool, error) {
				tid := before.Thread.ID
				runID, err := resolveRunID(before, args[1])
				if err != nil {
					return "", nil, nil, err
				}
				return fmt.Sprintf("Started run %s on thread %s", runID, tid),
					domain.QueuedRunStartCommand{
						BaseCommand: newBaseCommand(tid, domain.CmdQueuedRunStart),
						RunID:       runID,
					},
					func(run domain.Run) bool { return run.ID == runID },
					nil
			})
		},
	}
}

func newQueueMoveCmd(st *rootState) *cobra.Command {
	var before string
	cmd := &cobra.Command{
		Use:   "move <thread-id> <run-id>",
		Short: "Move a queued message before another one, or to the end",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.editQueue(cmd, args[0], func(proj domain.ThreadProjection) (string, domain.Command, error) {
				tid := proj.Thread.ID
				runID, err := resolveRunID(proj, args[1])
				if err != nil {
					return "", nil, err
				}
				command := domain.QueuedRunReorderCommand{
					BaseCommand: newBaseCommand(tid, domain.CmdQueuedRunReorder),
					RunID:       runID,
				}
				done := fmt.Sprintf("Moved run %s to the end of the queue", runID)
				if before != "" {
					beforeID, err := resolveRunID(proj, before)
					if err != nil {
						return "", nil, err
					}
					command.BeforeRunID = &beforeID
					done = fmt.Sprintf("Moved run %s before run %s", runID, beforeID)
				}
				return done, command, nil
			})
		},
	}
	cmd.Flags().StringVar(&before, "before", "", "Queued run ID to move in front of (default: the end)")
	return cmd
}

func newQueueCancelCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:   "cancel <thread-id> <run-id>",
		Short: "Remove a queued message",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.editQueue(cmd, args[0], func(proj domain.ThreadProjection) (string, domain.Command, error) {
				tid := proj.Thread.ID
				runID, err := resolveRunID(proj, args[1])
				if err != nil {
					return "", nil, err
				}
				return fmt.Sprintf("Cancelled queued run %s", runID),
					domain.QueuedRunCancelCommand{
						BaseCommand: newBaseCommand(tid, domain.CmdQueuedRunCancel),
						RunID:       runID,
					},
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
	return s.withController(cmd, func(ctx context.Context, a *app.App) error {
		proj, err := resolveThreadProjection(ctx, a, rawThreadID)
		if err != nil {
			return err
		}
		done, command, err := build(proj)
		if err != nil {
			return err
		}
		receipt, err := a.Submit(ctx, command)
		if err = errors.Join(err, a.Drain(ctx)); err != nil {
			return err
		}
		return s.writeResult(cmd, map[string]any{"threadId": proj.Thread.ID, "receipt": receipt}, "%s\n", done)
	})
}

func (s *rootState) runQueued(
	cmd *cobra.Command,
	rawThreadID string,
	build func(domain.ThreadProjection) (string, domain.Command, func(domain.Run) bool, error),
) error {
	return s.withController(cmd, func(ctx context.Context, a *app.App) error {
		before, err := resolveThreadProjection(ctx, a, rawThreadID)
		if err != nil {
			return err
		}
		threadID := before.Thread.ID
		started, command, selected, err := build(before)
		if err != nil {
			return err
		}
		receipt, err := a.Submit(ctx, command)
		if err != nil {
			return errors.Join(err, a.Drain(ctx))
		}
		out := cmd.OutOrStdout()
		if !s.asJSON {
			fmt.Fprintln(out, started)
		}
		if a.IsReader() {
			if s.asJSON {
				return s.writeJSON(cmd, map[string]any{"threadId": threadID, "receipt": receipt})
			}
			return nil
		}

		drainErr := s.drainWatching(ctx, a, cmd.ErrOrStderr(), threadAndSubagents(threadID))
		after, err := loadProjection(context.WithoutCancel(ctx), a, threadID)
		if err != nil {
			return errors.Join(drainErr, err)
		}
		wanted := slices.DeleteFunc(before.QueuedPrompts(), func(run domain.Run) bool { return !selected(run) })
		ran := make([]domain.Run, 0, len(wanted))
		for _, queued := range wanted {
			if at := slices.IndexFunc(after.Runs, func(run domain.Run) bool { return run.ID == queued.ID }); at >= 0 {
				ran = append(ran, after.Runs[at])
			}
		}
		reported := waitedRuns(after, ran)
		outcome := cmp.Or(drainErr, s.firstFailure(after, reported))
		if s.asJSON {
			payload := map[string]any{"threadId": threadID, "receipt": receipt, "runs": reported}
			if outcome != nil {
				payload["error"] = outcome.Error()
			}
			return errors.Join(s.writeJSON(cmd, payload), outcome)
		}
		printRunResults(out, after, reported)
		return outcome
	})
}
