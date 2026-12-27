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
	"github.com/tyk-swe/xocode/internal/client"
	"github.com/tyk-swe/xocode/internal/domain"
)

type InputRequiredError struct {
	Request domain.RuntimeRequest
}

func (e *InputRequiredError) Error() string {
	return fmt.Sprintf("thread %s needs input for request %s", e.Request.ThreadID, e.Request.ID)
}

type waitOutputOptions struct {
	quiet       bool
	outputOnly  bool
	initialSeen map[domain.TurnItemID]domain.TurnItemStatus
}

func (s *rootState) drainWatching(
	ctx context.Context,
	a *client.Client,
	out io.Writer,
	id domain.ThreadID,
	opts waitOutputOptions,
) error {
	showProgress := !s.asJSON && !opts.quiet && !opts.outputOnly
	waitCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var onInput context.CancelCauseFunc
	if s.asJSON {
		onInput = cancel
	}
	stopWatching := s.watchActivity(waitCtx, a, out, watchOptions{
		relevant:       threadAndSubagents(id),
		progressThread: id,
		initialSeen:    opts.initialSeen,
		showProgress:   showProgress,
		onInput:        onInput,
	})
	defer stopWatching()
	err := a.WaitThread(waitCtx, id)
	if err != nil && ctx.Err() == nil && waitCtx.Err() != nil {
		return context.Cause(waitCtx)
	}
	if ctx.Err() != nil {
		return fmt.Errorf("stopped waiting for %s, work continues on the server (use xocode thread stop %s to interrupt): %w", id, id, ctx.Err())
	}
	return err
}

func (s *rootState) awaitMessage(
	ctx context.Context,
	a *client.Client,
	out io.Writer,
	threadID domain.ThreadID,
	messageID domain.MessageID,
	opts waitOutputOptions,
) (domain.Run, domain.ThreadProjection, error) {
	showProgress := !s.asJSON && !opts.quiet && !opts.outputOnly
	waitCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var onInput context.CancelCauseFunc
	if s.asJSON {
		onInput = cancel
	}
	stopWatching := s.watchActivity(waitCtx, a, out, watchOptions{
		relevant:       threadAndSubagents(threadID),
		progressThread: threadID,
		initialSeen:    opts.initialSeen,
		showProgress:   showProgress,
		onInput:        onInput,
	})
	defer stopWatching()
	run, proj, err := a.WaitForSentMessage(waitCtx, threadID, messageID)
	if err != nil && ctx.Err() == nil && waitCtx.Err() != nil {
		return run, proj, context.Cause(waitCtx)
	}
	if ctx.Err() != nil {
		return run, proj, fmt.Errorf("stopped waiting for %s, work continues on the server (use xocode thread stop %s to interrupt): %w", threadID, threadID, ctx.Err())
	}
	return run, proj, err
}

func (s *rootState) finishAwaitedMessage(
	cmd *cobra.Command,
	a *client.Client,
	threadID domain.ThreadID,
	messageID domain.MessageID,
	opts waitOutputOptions,
	jsonPayload func(domain.Run, domain.ThreadProjection) map[string]any,
) error {
	run, proj, waitErr := s.awaitMessage(cmd.Context(), a, cmd.ErrOrStderr(), threadID, messageID, opts)
	if pending, ok := errors.AsType[*InputRequiredError](waitErr); ok {
		if err := s.writeJSON(cmd, map[string]any{"status": "needs_input", "threadId": threadID, "messageId": messageID, "request": pending.Request}); err != nil {
			return err
		}
		return pending
	}
	if run.ID == "" {
		return waitErr
	}
	runs := waitedRuns(proj, []domain.Run{run})
	outcome := cmp.Or(waitErr, s.firstFailure(proj, runs))
	if s.asJSON {
		payload := jsonPayload(run, proj)
		if outcome != nil {
			payload["error"] = outcome.Error()
		}
		return cmp.Or(s.writeJSON(cmd, payload), outcome)
	}
	if opts.outputOnly || opts.quiet {
		printAssistantRepliesOnly(cmd.OutOrStdout(), proj, runs)
		return outcome
	}
	printRunResults(cmd.OutOrStdout(), proj, runs)
	return outcome
}

func (s *rootState) runFailure(proj domain.ThreadProjection, run domain.Run) error {
	switch run.Status {
	case domain.RunStatusCompleted:
		return nil
	case domain.RunStatusQueued:
		if proj.AwaitsWorktree() {
			return fmt.Errorf("run %s waits for the thread's worktree, retry its preparation with `%s thread retry %s`",
				run.ID, s.invocation(), proj.Thread.ID)
		}
		return fmt.Errorf("run %s is held in the queue, resume it with `%s thread queue resume %s`",
			run.ID, s.invocation(), proj.Thread.ID)
	}
	failure := fmt.Errorf("run %s ended with status %s", run.ID, run.Status)
	if detail := app.RunFailureDetail(proj, run); detail != "" {
		failure = fmt.Errorf("%w: %s", failure, detail)
	}
	if retry, retriable := proj.PreparationToRetry(); retriable && retry.ID == run.ID {
		return fmt.Errorf("%w, retry it with `%s thread retry %s`", failure, s.invocation(), proj.Thread.ID)
	}
	return failure
}

func newThreadRetryCmd(st *rootState) *cobra.Command {
	var outputOnly, quiet bool
	cmd := &cobra.Command{
		Use:               "retry <thread-id>",
		Short:             "Retry the worktree creation or setup scripts that failed a thread's first run",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: st.completeThreadIDArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateWaitOutputFlags(st.asJSON, true, outputOnly); err != nil {
				return err
			}
			return withResolved(cmd, st.withClient, args[0], resolveThreadProjection, func(ctx context.Context, a *client.Client, proj domain.ThreadProjection) error {
				run, retriable := proj.PreparationToRetry()
				if !retriable {
					return fmt.Errorf("thread %s has no failed worktree or setup step to retry", proj.Thread.ID)
				}
				if _, err := a.Submit(ctx, domain.PreparedRunRetryCommand{
					BaseCommand: domain.NewBaseCommand(proj.Thread.ID, domain.CmdPreparedRunRetry),
				}); err != nil {
					return err
				}
				if !st.asJSON && !quiet && !outputOnly {
					fmt.Fprintf(cmd.OutOrStdout(), "Retrying run %s\n", run.ID)
				}
				return st.finishAwaitedMessage(cmd, a, proj.Thread.ID, run.UserMessageID, waitOutputOptions{
					quiet:       quiet,
					outputOnly:  outputOnly,
					initialSeen: snapshotSeenItems(proj),
				}, func(run domain.Run, finalProj domain.ThreadProjection) map[string]any {
					return map[string]any{"thread": finalProj.Thread, "run": run}
				})
			})
		},
	}
	cmd.Flags().BoolVar(&outputOnly, "output-only", false, "Print only the final assistant reply to stdout")
	cmd.Flags().BoolVarP(&quiet, "quiet", "q", false, "Suppress progress updates and status banners")
	return cmd
}

func waitedRuns(proj domain.ThreadProjection, asked []domain.Run) []domain.Run {
	runs := slices.Clone(asked)
	for _, sent := range asked {
		for _, result := range proj.TaskResultRunsAfter(sent) {
			if !slices.ContainsFunc(runs, func(run domain.Run) bool { return run.ID == result.ID }) {
				runs = append(runs, result)
			}
		}
	}
	return runs
}

func (s *rootState) firstFailure(proj domain.ThreadProjection, runs []domain.Run) error {
	for _, run := range runs {
		if err := s.runFailure(proj, run); err != nil {
			return err
		}
	}
	return nil
}

func printAssistantRepliesOnly(out io.Writer, proj domain.ThreadProjection, runs []domain.Run) {
	printed := false
	for _, run := range runs {
		reply := latestAssistantMessage(proj, &run.ID)
		if reply == "" {
			continue
		}
		if printed {
			fmt.Fprintln(out)
		}
		fmt.Fprintln(out, reply)
		printed = true
	}
}

func printRunResults(out io.Writer, proj domain.ThreadProjection, runs []domain.Run) {
	for _, run := range runs {
		printRunResult(out, proj, run)
	}
}

func printRunResult(out io.Writer, proj domain.ThreadProjection, run domain.Run) {
	fmt.Fprintf(out, "Run %s status: %s\n", run.ID, run.Status)
	for _, item := range proj.TurnItems {
		if item.Type == domain.TurnItemSystemNotice && item.RunID != nil && *item.RunID == run.ID {
			fmt.Fprintf(out, "Note: %s\n", item.Text)
		}
	}
	if reply := latestAssistantMessage(proj, &run.ID); reply != "" {
		fmt.Fprintf(out, "\n%s\n", reply)
	}
}
