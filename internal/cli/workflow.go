package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/client"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/workflow"
)

func newWorkflowCmd(st *rootState) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "workflow",
		Short: "Discover, run, inspect, signal, answer, withdraw, resume, and cancel durable workflows",
	}

	cmd.AddCommand(
		newWorkflowStoreCmd(st), newHooksCmd(st),
		newWorkflowDefsCmd(st),
		newWorkflowRunCmd(st),
		newWorkflowListCmd(st),
		newWorkflowShowCmd(st),
		newWorkflowAsksCmd(st),
		newWorkflowAnswerCmd(st),
		newWorkflowSignalCmd(st),
		newWorkflowWithdrawCmd(st),
		newWorkflowResumeCmd(st),
		newWorkflowCancelCmd(st),
	)
	return cmd
}

func newWorkflowDefsCmd(st *rootState) *cobra.Command {
	var projectFlag string

	cmd := &cobra.Command{
		Use:   "defs",
		Short: "List discovered YAML workflow definitions (~/.xocode/workflows and <project>/.xocode/workflows)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			homeDir, err := st.localHomeDir()
			if err != nil {
				return err
			}

			projectDir := ""
			if strings.TrimSpace(projectFlag) != "" {
				if err := st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
					if p, err := a.ResolveProject(ctx, projectFlag); err == nil {
						projectDir = p.WorkspaceRoot
					} else {
						projectDir = projectFlag
					}
					return nil
				}); err != nil {
					return err
				}
			} else if cwd, err := os.Getwd(); err == nil {
				projectDir = cwd
			}

			defs, err := app.DiscoverWorkflows(homeDir, projectDir)
			if err != nil {
				return err
			}
			return writeList(st, cmd, defs, "No workflow definitions found.",
				"NAME\tVERSION\tSTEPS\tSOURCE\tDESCRIPTION",
				func(w io.Writer, d workflow.Definition) {
					fmt.Fprintf(w, "%s\t%d\t%d\t%s\t%s\n",
						d.Name, d.Version, len(d.Steps), d.SourcePath, truncateText(d.Description, 50))
				})
		},
	}

	cmd.Flags().StringVar(&projectFlag, "project", "", "Project ID, path, or title (default: current directory)")
	return cmd
}

func (s *rootState) watchWorkflowExec(
	ctx context.Context,
	a *client.Client,
	errOut io.Writer,
	quiet bool,
	runID domain.WorkflowRunID,
	fn func(context.Context) (domain.WorkflowRun, error),
) (domain.WorkflowRun, error) {
	showProgress := !s.asJSON && !quiet
	var initialSteps map[domain.WorkflowStepID]domain.WorkflowStepStatus
	var initialSeen map[domain.TurnItemID]domain.TurnItemStatus
	if showProgress && runID != "" {
		if detail, ok, err := a.WorkflowRun(ctx, runID); err == nil && ok {
			initialSteps = make(map[domain.WorkflowStepID]domain.WorkflowStepStatus, len(detail.Steps))
			seenThreadIDs := make(map[domain.ThreadID]struct{})
			var activeThreadIDs []domain.ThreadID
			for _, step := range detail.Steps {
				initialSteps[step.ID] = step.Status
				if step.ThreadID == nil || *step.ThreadID == "" || domain.IsWorkflowStepTerminal(step.Status) {
					continue
				}
				threadID := *step.ThreadID
				if _, dup := seenThreadIDs[threadID]; dup {
					continue
				}
				seenThreadIDs[threadID] = struct{}{}
				activeThreadIDs = append(activeThreadIDs, threadID)
			}
			for _, proj := range fetchThreadsConcurrently(ctx, a, activeThreadIDs) {
				if proj == nil {
					continue
				}
				if initialSeen == nil {
					initialSeen = make(map[domain.TurnItemID]domain.TurnItemStatus)
				}
				maps.Copy(initialSeen, snapshotSeenItems(*proj))
			}
		}
	}
	waitCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var onInput context.CancelCauseFunc
	if s.asJSON {
		onInput = cancel
	}
	stopWatching := s.watchActivity(waitCtx, a, errOut, watchOptions{
		relevant:      everyThread,
		workflowRunID: runID,
		watchWorkflow: true,
		initialSeen:   initialSeen,
		initialSteps:  initialSteps,
		showProgress:  showProgress,
		onInput:       onInput,
	})
	defer stopWatching()
	run, err := fn(waitCtx)
	if err != nil && ctx.Err() == nil && waitCtx.Err() != nil {
		return run, context.Cause(waitCtx)
	}
	if ctx.Err() != nil {
		return run, fmt.Errorf("stopped waiting, accepted work continues on the server (see xocode workflow list): %w", ctx.Err())
	}
	return run, err
}

func (s *rootState) writeWorkflowRunResult(
	cmd *cobra.Command,
	a *client.Client,
	run domain.WorkflowRun,
	detailRunID domain.WorkflowRunID,
	runErr error,
	requireRunID bool,
	header string,
) error {
	if pending, ok := errors.AsType[*InputRequiredError](runErr); ok {
		payload := map[string]any{"status": "needs_input", "request": pending.Request}
		if id := detailRunID; id != "" {
			payload["runId"] = id
		} else if run.ID != "" {
			payload["runId"] = run.ID
		}
		if err := s.writeJSON(cmd, payload); err != nil {
			return err
		}
		return pending
	}
	detail, _, _ := a.WorkflowRun(context.Background(), detailRunID)
	if requireRunID && run.ID == "" {
		return runErr
	}
	if s.asJSON {
		payload := map[string]any{
			"run":   run,
			"steps": detail.Steps,
			"asks":  detail.Asks,
		}
		if runErr != nil {
			payload["error"] = runErr.Error()
		}
		_ = s.writeJSON(cmd, payload)
		return runErr
	}
	out := cmd.OutOrStdout()
	fmt.Fprintln(out, header)
	if run.Detail != "" {
		fmt.Fprintf(out, "Detail: %s\n", run.Detail)
	}
	printPendingWorkflowAsks(out, s.invocation(), run.ID, detail.Asks)
	return runErr
}

func (s *rootState) runWorkflowAsync(
	cmd *cobra.Command,
	a *client.Client,
	runID domain.WorkflowRunID,
	quiet bool,
	resume func(context.Context, domain.WorkflowRunID) (domain.WorkflowRun, error),
) (domain.WorkflowRun, error) {
	return s.watchWorkflowExec(cmd.Context(), a, cmd.ErrOrStderr(), quiet, runID, func(ctx context.Context) (domain.WorkflowRun, error) {
		return resume(ctx, runID)
	})
}

func (s *rootState) reportWorkflowRun(
	cmd *cobra.Command,
	a *client.Client,
	run domain.WorkflowRun,
	runID domain.WorkflowRunID,
	runErr error,
	header string,
) error {
	return s.writeWorkflowRunResult(cmd, a, run, runID, runErr, false, header)
}

func newWorkflowRunCmd(st *rootState) *cobra.Command {
	var labels workflow.Labels
	var (
		projectFlag string
		inputPairs  []string
		dedupeKey   string
		quietFlag   bool
	)

	cmd := &cobra.Command{
		Use:   "run <name-or-yaml-path>",
		Short: "Start a durable workflow by definition name or YAML file path",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				project, err := resolveProjectForFlag(ctx, a, projectFlag, true)
				if err != nil {
					return err
				}
				rawInputs, err := parseKeyValuePairs(inputPairs, "--input")
				if err != nil {
					return err
				}
				var inputs map[string]any
				if len(rawInputs) > 0 {
					inputs = make(map[string]any, len(rawInputs))
					for k, v := range rawInputs {
						inputs[k] = v
					}
				}

				run, runErr := st.watchWorkflowExec(ctx, a, cmd.ErrOrStderr(), quietFlag, "", func(waitCtx context.Context) (domain.WorkflowRun, error) {
					return a.StartLabeledWorkflow(waitCtx, project.ID, args[0], inputs, dedupeKey, labels)
				})
				header := fmt.Sprintf("Workflow run %s (%s): %s", run.ID, run.WorkflowName, run.Status)
				return st.writeWorkflowRunResult(cmd, a, run, run.ID, runErr, true, header)
			})
		},
	}

	cmd.Flags().StringVar(&projectFlag, "project", "", "Project ID, path, or title (default: current directory)")
	cmd.Flags().StringVar(&labels.Tag, "tag", "", "Workflow tag")
	cmd.Flags().StringVar(&labels.Subject, "subject", "", "Workflow subject")
	cmd.Flags().StringArrayVar(&inputPairs, "input", nil, "Workflow input in key=value format (repeatable)")
	cmd.Flags().StringVar(&dedupeKey, "key", "", "Optional idempotency/deduplication key")
	cmd.Flags().BoolVarP(&quietFlag, "quiet", "q", false, "Suppress progress updates")
	return cmd
}

func newWorkflowListCmd(st *rootState) *cobra.Command {
	var labels workflow.Labels
	var (
		projectFlag string
		statusFlag  string
	)

	cmd := &cobra.Command{
		Use:   "list",
		Short: "List persisted workflow runs",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			status, err := validateWorkflowRunStatus(statusFlag)
			if err != nil {
				return err
			}
			return withResolved(cmd, st.withClient, projectFlag, resolveOptionalProjectID, func(ctx context.Context, a *client.Client, projectID domain.ProjectID) error {
				runs, err := a.ListWorkflowRuns(ctx, projectID, status)
				if err != nil {
					return err
				}
				runs = slices.DeleteFunc(runs, func(r domain.WorkflowRun) bool { return !labels.Matches(r) })
				return writeList(st, cmd, runs, "No workflow runs found.",
					"RUN ID\tWORKFLOW\tSTATUS\tSTEP\tTITLE",
					func(w io.Writer, r domain.WorkflowRun) {
						fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%s\n",
							r.ID, r.WorkflowName, r.Status, r.CurrentStep, truncateText(r.Title, 50))
					})
			})
		},
	}

	cmd.Flags().StringVar(&projectFlag, "project", "", "Filter by project ID, path, or title")
	cmd.Flags().StringVar(&labels.Tag, "tag", "", "Workflow tag")
	cmd.Flags().StringVar(&labels.Subject, "subject", "", "Workflow subject")
	cmd.Flags().StringVar(&statusFlag, "status", "", "Filter by run status ("+strings.Join(validWorkflowStatuses, ", ")+")")
	return cmd
}

func newWorkflowShowCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:   "show <run-id>",
		Short: "Show a workflow run, its checkpointed steps, and asks",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withResolved(cmd, st.withClient, args[0], resolveWorkflowRunID, func(ctx context.Context, a *client.Client, runID domain.WorkflowRunID) error {
				detail, ok, err := a.WorkflowRun(ctx, runID)
				if err != nil {
					return err
				}
				if !ok {
					return fmt.Errorf("%w: %s", workflow.ErrRunNotFound, runID)
				}
				if st.asJSON {
					return st.writeJSON(cmd, detail)
				}

				out := cmd.OutOrStdout()
				fmt.Fprintf(out, "Run:      %s\n", detail.Run.ID)
				fmt.Fprintf(out, "Workflow: %s (v%d)\n", detail.Run.WorkflowName, detail.Run.Version)
				fmt.Fprintf(out, "Title:    %s\n", detail.Run.Title)
				fmt.Fprintf(out, "Status:   %s\n", detail.Run.Status)
				if detail.Run.Detail != "" {
					fmt.Fprintf(out, "Detail:   %s\n", detail.Run.Detail)
				}

				if len(detail.Steps) > 0 {
					fmt.Fprintf(out, "\nSteps (%d):\n", len(detail.Steps))
					tw := newTabWriter(out)
					fmt.Fprintln(tw, "  ORD\tNAME\tKIND\tSTATUS\tTHREAD\tOUTPUT")
					for _, step := range detail.Steps {
						tid := "-"
						if step.ThreadID != nil {
							tid = string(*step.ThreadID)
						}
						fmt.Fprintf(tw, "  %d\t%s\t%s\t%s\t%s\t%s\n",
							step.Ordinal, step.Name, step.Kind, step.Status, tid, truncateText(step.Output, 60))
					}
					_ = tw.Flush()
				}

				if len(detail.Asks) > 0 {
					fmt.Fprintf(out, "\nAsks (%d):\n", len(detail.Asks))
					for _, ask := range detail.Asks {
						fmt.Fprintf(out, "  %s [%s] step=%s question=%q", ask.ID, ask.Status, ask.StepName, ask.Question)
						if ask.Choice != "" {
							fmt.Fprintf(out, " choice=%q", ask.Choice)
						}
						fmt.Fprintln(out)
					}
				}
				return nil
			})
		},
	}
}

func newWorkflowAsksCmd(st *rootState) *cobra.Command {
	var kind string
	var runFlag string

	cmd := &cobra.Command{
		Use:   "asks",
		Short: "List pending human approval/decision ask gates",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return withResolved(cmd, st.withClient, runFlag, resolveOptionalWorkflowRunID, func(ctx context.Context, a *client.Client, runID domain.WorkflowRunID) error {
				asks, err := a.OpenWorkflowAsks(ctx, runID)
				if err != nil {
					return err
				}
				asks = slices.DeleteFunc(asks, func(ask domain.WorkflowAsk) bool { return kind != "" && ask.Kind != kind })
				return writeList(st, cmd, asks, "No pending workflow asks.",
					"ASK ID\tRUN ID\tSTEP\tCHOICES\tQUESTION",
					func(w io.Writer, ask domain.WorkflowAsk) {
						choices := make([]string, 0, len(ask.Choices))
						for _, c := range ask.Choices {
							choices = append(choices, c.Value)
						}
						fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n",
							ask.ID, ask.WorkflowRunID, ask.StepName, strings.Join(choices, ","), truncateText(ask.Question, 60))
					})
			})
		},
	}

	cmd.Flags().StringVar(&kind, "kind", "", "Filter questions by kind")
	cmd.Flags().StringVar(&runFlag, "run", "", "Filter pending asks by workflow run ID")
	return cmd
}

func newWorkflowAnswerCmd(st *rootState) *cobra.Command {
	var (
		choiceFlag string
		reasonFlag string
		textFlag   string
		resumeFlag bool
		quietFlag  bool
	)

	cmd := &cobra.Command{
		Use:   "answer <run-id> <ask-id>",
		Short: "Answer a pending human ask gate on a workflow run",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			choice := strings.TrimSpace(choiceFlag)
			reason := strings.TrimSpace(reasonFlag)
			text := strings.TrimSpace(textFlag)
			if choice == "" && text != "" {
				choice = text
			} else if reason == "" && text != "" {
				reason = text
			}
			if choice == "" {
				return fmt.Errorf("provide --choice or --text")
			}

			return withResolved(cmd, st.withClient, args[0], resolveWorkflowRunID, func(ctx context.Context, a *client.Client, runID domain.WorkflowRunID) error {
				detail, ok, err := a.WorkflowRun(ctx, runID)
				if err != nil {
					return err
				}
				if !ok {
					return fmt.Errorf("%w: %s", workflow.ErrRunNotFound, runID)
				}
				askID, err := resolveWorkflowAskID(detail.Asks, args[1])
				if err != nil {
					return err
				}

				ask, err := a.AnswerWorkflowAsk(ctx, runID, askID, workflow.AskAnswer{
					Choice: choice,
					Reason: reason,
				})
				if err != nil {
					return err
				}

				var resumedRun *domain.WorkflowRun
				var resumeErr error
				if resumeFlag {
					r, rerr := st.runWorkflowAsync(cmd, a, runID, quietFlag, a.ResumeWorkflow)
					if r.ID != "" {
						resumedRun = &r
					}
					resumeErr = rerr
				}

				if pending, ok := errors.AsType[*InputRequiredError](resumeErr); ok {
					if err := st.writeJSON(cmd, map[string]any{
						"status":  "needs_input",
						"runId":   runID,
						"ask":     ask,
						"request": pending.Request,
					}); err != nil {
						return err
					}
					return pending
				}

				if st.asJSON {
					payload := map[string]any{"ask": ask}
					if resumedRun != nil {
						payload["run"] = resumedRun
					}
					if resumeErr != nil {
						payload["error"] = resumeErr.Error()
					}
					_ = st.writeJSON(cmd, payload)
					return resumeErr
				}

				out := cmd.OutOrStdout()
				fmt.Fprintf(out, "Answered ask %s on run %s (choice=%q)\n", ask.ID, runID, ask.Choice)
				if resumedRun != nil {
					fmt.Fprintf(out, "Resumed run %s: %s\n", resumedRun.ID, resumedRun.Status)
					if detail, ok, derr := a.WorkflowRun(context.Background(), runID); derr == nil && ok {
						printPendingWorkflowAsks(out, st.invocation(), runID, detail.Asks)
					}
				}
				return resumeErr
			})
		},
	}

	cmd.Flags().StringVar(&choiceFlag, "choice", "", "Selected choice value")
	cmd.Flags().StringVar(&reasonFlag, "reason", "", "Optional rationale or comment")
	cmd.Flags().StringVar(&textFlag, "text", "", "Free-text answer (used as choice if --choice omitted, else reason)")
	cmd.Flags().BoolVar(&resumeFlag, "resume", false, "Immediately resume the workflow run after answering")
	cmd.Flags().BoolVarP(&quietFlag, "quiet", "q", false, "Suppress progress updates")
	return cmd
}

func newWorkflowSignalCmd(st *rootState) *cobra.Command {
	var (
		projectFlag  string
		runFlag      string
		waitFlag     string
		workflowFlag string
		channelFlag  string
		valueFlag    string
		quietFlag    bool
	)

	cmd := &cobra.Command{
		Use:   "signal",
		Short: "Wake a waiting workflow step with a JSON value and resume its run",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return withResolved(cmd, st.withClient, projectFlag, resolveOptionalProjectID, func(ctx context.Context, a *client.Client, projectID domain.ProjectID) error {
				runID, err := resolveOptionalWorkflowRunID(ctx, a, runFlag)
				if err != nil {
					return err
				}
				addr := workflow.SignalAddress{
					RunID:    runID,
					Wait:     waitFlag,
					Workflow: workflowFlag,
					Channel:  channelFlag,
				}
				wait, err := a.FindWorkflowWait(ctx, projectID, addr)
				if err != nil {
					if workflowFlag != "" && channelFlag != "" && strings.Contains(err.Error(), workflow.ErrNothingWaiting.Error()) {
						res, sendErr := a.SendWorkflowSignal(ctx, projectID, addr, json.RawMessage(valueFlag))
						if sendErr != nil {
							return sendErr
						}
						if res.Buffered {
							return st.writeResult(cmd, map[string]any{
								"buffered":  true,
								"duplicate": res.Duplicate,
								"workflow":  workflowFlag,
								"channel":   channelFlag,
							}, "Buffered signal for workflow %s channel %q\n", workflowFlag, channelFlag)
						}
						header := fmt.Sprintf("Signalled %q on workflow run %s: %s", res.StepName, res.Run.ID, res.Run.Status)
						return st.reportWorkflowRun(cmd, a, res.Run, res.Run.ID, nil, header)
					}
					return err
				}
				run, runErr := st.watchWorkflowExec(ctx, a, cmd.ErrOrStderr(), quietFlag, wait.Run.ID, func(waitCtx context.Context) (domain.WorkflowRun, error) {
					return a.SignalWorkflow(waitCtx, wait, json.RawMessage(valueFlag))
				})
				header := fmt.Sprintf("Signalled %q on workflow run %s: %s", wait.Step.Name, run.ID, run.Status)
				return st.reportWorkflowRun(cmd, a, run, wait.Run.ID, runErr, header)
			})
		},
	}

	cmd.Flags().StringVar(&projectFlag, "project", "", "Only signal runs in this project ID, path, or title")
	cmd.Flags().StringVar(&runFlag, "run", "", "Workflow run ID, used with --wait")
	cmd.Flags().StringVar(&waitFlag, "wait", "", "Waiting step in the run")
	cmd.Flags().StringVar(&workflowFlag, "workflow", "", "Workflow name, used with --channel")
	cmd.Flags().StringVar(&channelFlag, "channel", "", "Channel the wait step listens on")
	cmd.Flags().StringVar(&valueFlag, "value", "", `JSON value for the step, or {"choice":"...","reason":"..."} for a question`)
	cmd.Flags().BoolVarP(&quietFlag, "quiet", "q", false, "Suppress progress updates")
	_ = cmd.MarkFlagRequired("value")
	return cmd
}

func newWorkflowWithdrawCmd(st *rootState) *cobra.Command {
	var (
		reason    string
		quietFlag bool
	)

	cmd := &cobra.Command{
		Use:   "withdraw <run-id> <ask-step>",
		Short: "End an open workflow question unanswered and resume its run",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withResolved(cmd, st.withClient, args[0], resolveWorkflowRunID, func(ctx context.Context, a *client.Client, runID domain.WorkflowRunID) error {
				wait, err := a.FindWorkflowWait(ctx, "", workflow.SignalAddress{RunID: runID, Wait: args[1]})
				if err != nil {
					return err
				}
				run, runErr := st.watchWorkflowExec(ctx, a, cmd.ErrOrStderr(), quietFlag, runID, func(waitCtx context.Context) (domain.WorkflowRun, error) {
					return a.WithdrawWorkflowAsk(waitCtx, wait, reason)
				})
				header := fmt.Sprintf("Withdrew %q on workflow run %s: %s", args[1], run.ID, run.Status)
				return st.reportWorkflowRun(cmd, a, run, runID, runErr, header)
			})
		},
	}

	cmd.Flags().StringVar(&reason, "reason", "", "Optional reason recorded on the question")
	cmd.Flags().BoolVarP(&quietFlag, "quiet", "q", false, "Suppress progress updates")
	return cmd
}

func newWorkflowResumeCmd(st *rootState) *cobra.Command {
	var quietFlag bool

	cmd := &cobra.Command{
		Use:   "resume <run-id>",
		Short: "Resume a paused, interrupted, or failed workflow run from its last checkpointed step",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withResolved(cmd, st.withClient, args[0], resolveWorkflowRunID, func(ctx context.Context, a *client.Client, runID domain.WorkflowRunID) error {
				run, runErr := st.runWorkflowAsync(cmd, a, runID, quietFlag, a.ResumeWorkflow)
				header := fmt.Sprintf("Workflow run %s: %s", run.ID, run.Status)
				return st.reportWorkflowRun(cmd, a, run, runID, runErr, header)
			})
		},
	}

	cmd.Flags().BoolVarP(&quietFlag, "quiet", "q", false, "Suppress progress updates")
	return cmd
}

func newWorkflowCancelCmd(st *rootState) *cobra.Command {
	var reason string

	cmd := &cobra.Command{
		Use:   "cancel <run-id>",
		Short: "Cancel an active or paused workflow run",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withResolved(cmd, st.withClient, args[0], resolveWorkflowRunID, func(ctx context.Context, a *client.Client, runID domain.WorkflowRunID) error {
				run, err := a.CancelWorkflow(ctx, runID, reason)
				if err != nil {
					return err
				}
				return st.writeResult(cmd, run, "Cancelled workflow run %s (%s)\n", run.ID, run.Detail)
			})
		},
	}

	cmd.Flags().StringVar(&reason, "reason", "", "Optional cancellation reason")
	return cmd
}

var validWorkflowStatuses = []string{
	string(domain.WorkflowRunPending), string(domain.WorkflowRunRunning), string(domain.WorkflowRunWaiting),
	string(domain.WorkflowRunPaused), string(domain.WorkflowRunCompleted), string(domain.WorkflowRunFailed),
	string(domain.WorkflowRunStopped), string(domain.WorkflowRunCancelled),
}

func validateWorkflowRunStatus(raw string) (domain.WorkflowRunStatus, error) {
	status := strings.ToLower(strings.TrimSpace(raw))
	if status == "" || slices.Contains(validWorkflowStatuses, status) {
		return domain.WorkflowRunStatus(status), nil
	}
	return "", fmt.Errorf("invalid --status %q (expected one of %s)", raw, strings.Join(validWorkflowStatuses, ", "))
}

func printPendingWorkflowAsks(out io.Writer, invocation string, runID domain.WorkflowRunID, asks []domain.WorkflowAsk) {
	for _, ask := range asks {
		if ask.Status != domain.WorkflowAskPending {
			continue
		}
		fmt.Fprintf(out, "Pending ask %s (%s): %s\n", ask.ID, ask.StepName, ask.Question)
		if len(ask.Choices) == 0 {
			fmt.Fprintf(out, "  %s workflow answer %s %s --text <value> --resume\n", invocation, runID, ask.ID)
			continue
		}
		for _, ch := range ask.Choices {
			reasonHint := ""
			if ch.RequireReason {
				reasonHint = " --reason <text>"
			}
			fmt.Fprintf(out, "  %s workflow answer %s %s --choice %s%s --resume\n",
				invocation, runID, ask.ID, shellQuote(ch.Value), reasonHint)
		}
	}
}

func newWorkflowStoreCmd(st *rootState) *cobra.Command {
	group := &cobra.Command{Use: "store", Short: "Read and write the shared workflow store"}
	storeShort := map[string]string{
		"list":   "List workflow store entries",
		"get":    "Get a workflow store entry",
		"set":    "Set a workflow store entry",
		"delete": "Delete a workflow store entry",
	}
	for _, name := range []string{"list", "get", "set", "delete"} {
		var prefix string
		c := &cobra.Command{Use: name + " <key>", Short: storeShort[name], Args: cobra.ExactArgs(1)}
		switch name {
		case "list":
			c.Use, c.Args = "list [prefix]", cobra.MaximumNArgs(1)
			c.Flags().StringVar(&prefix, "prefix", "", "Key prefix")
		case "get":
			c.Aliases = []string{"show", "inspect"}
		case "set":
			c.Use, c.Args = "set <key> <json-value>", cobra.ExactArgs(2)
		}
		c.RunE = func(cmd *cobra.Command, args []string) error {
			in := workflow.StoreRequest{Action: name, Key: prefix}
			if len(args) > 0 {
				in.Key = args[0]
			}
			if name == "set" {
				in.Value = json.RawMessage(args[1])
				if !json.Valid(in.Value) {
					return fmt.Errorf("expected a JSON value")
				}
			}
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				entries, err := a.WorkflowStore(ctx, in)
				if err != nil {
					return err
				}
				if name == "delete" {
					return st.writeResult(cmd, true, "Deleted %s\n", in.Key)
				}
				if name != "list" {
					return st.writeResult(cmd, entries[0], "%s\n", entries[0].Value)
				}
				return writeList(st, cmd, entries, "No entries", "KEY\tVALUE", func(w io.Writer, e workflow.Entry) { fmt.Fprintf(w, "%s\t%s\n", e.Key, e.Value) })
			})
		}
		group.AddCommand(c)
	}
	return group
}

func newHooksCmd(st *rootState) *cobra.Command {
	var project string
	var reveal bool
	group := &cobra.Command{
		Use:     "webhooks",
		Aliases: []string{"hooks"},
		Short:   "List workflow webhooks, revealing private URLs only on request",
		Args:    cobra.NoArgs,
	}
	group.PersistentFlags().StringVar(&project, "project", "", "Project ID, path or title")
	group.PersistentFlags().BoolVar(&reveal, "reveal", false, "Include private webhook URLs")
	run := func(cmd *cobra.Command, args []string) error {
		return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
			p, err := resolveProjectForFlag(ctx, a, project, false)
			if err != nil {
				return err
			}
			in := workflow.HookRequest{ProjectID: p.ID, Reveal: reveal}
			if len(args) == 2 {
				in.Reveal, in.Workflow, in.Name = true, args[0], args[1]
			}
			hooks, err := a.WorkflowHooks(ctx, in)
			if err != nil {
				return err
			}
			return writeList(st, cmd, hooks, "No webhooks", "WORKFLOW\tWEBHOOK\tURL", func(w io.Writer, h workflow.Hook) { fmt.Fprintf(w, "%s\t%s\t%s\n", h.Workflow, h.Name, h.URL) })
		})
	}
	group.RunE = run
	group.AddCommand(
		&cobra.Command{Use: "list", Args: cobra.NoArgs, RunE: run, Short: "List project workflow webhooks"},
		&cobra.Command{Use: "reveal <workflow> <webhook>", Args: cobra.ExactArgs(2), RunE: run, Short: "Reveal one private webhook URL"},
	)
	return group
}
