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
				proj, err := loadProjection(ctx, a, domain.ThreadID(args[0]))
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
			threadID := domain.ThreadID(args[0])
			return st.runQueued(cmd, threadID, fmt.Sprintf("Resumed the queue of thread %s", threadID),
				domain.QueueResumeCommand{BaseCommand: newBaseCommand(threadID, domain.CmdQueueResume)},
				func(domain.Run) bool { return true })
		},
	}
}

func newQueueStartCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:   "start <thread-id> <run-id>",
		Short: "Run one queued message now and leave the others held",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			threadID, runID := domain.ThreadID(args[0]), domain.RunID(args[1])
			return st.runQueued(cmd, threadID, fmt.Sprintf("Started run %s on thread %s", runID, threadID),
				domain.QueuedRunStartCommand{
					BaseCommand: newBaseCommand(threadID, domain.CmdQueuedRunStart),
					RunID:       runID,
				},
				func(run domain.Run) bool { return run.ID == runID })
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
			threadID, runID := domain.ThreadID(args[0]), domain.RunID(args[1])
			command := domain.QueuedRunReorderCommand{
				BaseCommand: newBaseCommand(threadID, domain.CmdQueuedRunReorder),
				RunID:       runID,
			}
			done := fmt.Sprintf("Moved run %s to the end of the queue", runID)
			if before != "" {
				beforeID := domain.RunID(before)
				command.BeforeRunID = &beforeID
				done = fmt.Sprintf("Moved run %s before run %s", runID, beforeID)
			}
			return st.editQueue(cmd, threadID, done, command)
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
			threadID, runID := domain.ThreadID(args[0]), domain.RunID(args[1])
			return st.editQueue(cmd, threadID, fmt.Sprintf("Cancelled queued run %s", runID),
				domain.QueuedRunCancelCommand{
					BaseCommand: newBaseCommand(threadID, domain.CmdQueuedRunCancel),
					RunID:       runID,
				})
		},
	}
}

func (s *rootState) editQueue(cmd *cobra.Command, threadID domain.ThreadID, done string, command domain.Command) error {
	return s.withController(cmd, func(ctx context.Context, a *app.App) error {
		receipt, err := a.Submit(ctx, command)
		if err = errors.Join(err, a.Drain(ctx)); err != nil {
			return err
		}
		return s.writeResult(cmd, map[string]any{"threadId": threadID, "receipt": receipt}, "%s\n", done)
	})
}

func (s *rootState) runQueued(
	cmd *cobra.Command,
	threadID domain.ThreadID,
	started string,
	command domain.Command,
	selected func(domain.Run) bool,
) error {
	return s.withController(cmd, func(ctx context.Context, a *app.App) error {
		before, err := loadProjection(ctx, a, threadID)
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
