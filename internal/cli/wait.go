package cli

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"slices"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/domain"
)

type waitOutputOptions struct {
	quiet       bool
	outputOnly  bool
	initialSeen map[domain.TurnItemID]domain.TurnItemStatus
}

func (s *rootState) drainWatching(ctx context.Context, a *app.App, out io.Writer) error {
	stopWatching := s.watchRequests(ctx, a, out, everyThread)
	defer stopWatching()
	return a.Drain(ctx)
}

func (s *rootState) awaitMessage(
	ctx context.Context,
	a *app.App,
	out io.Writer,
	threadID domain.ThreadID,
	messageID domain.MessageID,
	opts waitOutputOptions,
) (domain.Run, domain.ThreadProjection, error) {
	showProgress := !s.asJSON && !opts.quiet && !opts.outputOnly
	stopWatching := s.watchActivity(ctx, a, out, awaitedRequests(a, threadID), threadID, opts.initialSeen, showProgress)
	defer stopWatching()
	return a.WaitForSentMessage(ctx, threadID, messageID)
}

func awaitedRequests(a *app.App, threadID domain.ThreadID) func(domain.ThreadShell) bool {
	if a.IsReader() {
		return threadAndSubagents(threadID)
	}
	return everyThread
}

func (s *rootState) finishAwaitedMessage(
	cmd *cobra.Command,
	a *app.App,
	threadID domain.ThreadID,
	messageID domain.MessageID,
	opts waitOutputOptions,
	jsonPayload func(domain.Run, domain.ThreadProjection) map[string]any,
) error {
	run, proj, waitErr := s.awaitMessage(cmd.Context(), a, cmd.ErrOrStderr(), threadID, messageID, opts)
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
		return fmt.Errorf("run %s is held in the queue, resume it with `%s thread queue resume %s`",
			run.ID, s.invocation(), proj.Thread.ID)
	}
	if detail := app.RunFailureDetail(proj, run); detail != "" {
		return fmt.Errorf("run %s ended with status %s: %s", run.ID, run.Status, detail)
	}
	return fmt.Errorf("run %s ended with status %s", run.ID, run.Status)
}

func waitedRuns(proj domain.ThreadProjection, asked []domain.Run) []domain.Run {
	if len(asked) == 0 {
		return asked
	}
	followUps := slices.DeleteFunc(proj.TaskResultRunsAfter(asked[0]), func(run domain.Run) bool {
		return slices.ContainsFunc(asked, func(known domain.Run) bool { return known.ID == run.ID })
	})
	return slices.Concat(asked, followUps)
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
