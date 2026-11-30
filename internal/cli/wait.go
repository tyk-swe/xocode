package cli

import (
	"context"
	"fmt"
	"io"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/domain"
)

func (s *rootState) drain(ctx context.Context, a *app.App, out io.Writer) error {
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
) (domain.Run, domain.ThreadProjection, error) {
	stopWatching := s.watchRequests(ctx, a, out, threadAndSubagents(threadID))
	defer stopWatching()
	return a.WaitForSentMessage(ctx, threadID, messageID)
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

func printSentResult(out io.Writer, proj domain.ThreadProjection, sent domain.Run) {
	printRunResult(out, proj, sent)
	for _, run := range proj.TaskResultRunsAfter(sent) {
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
