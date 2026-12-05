package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/store"
	"github.com/tyk-swe/xocode/internal/workflow"
)

func newWorkflowCmd(st *rootState) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "workflow",
		Short: "Discover, run, inspect, signal, answer, withdraw, resume, and cancel durable workflows",
	}

	cmd.AddCommand(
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
			homeDir, err := st.effectiveHomeDir()
			if err != nil {
				return err
			}

			projectDir := ""
			if strings.TrimSpace(projectFlag) != "" {
				if err := st.withReader(cmd, func(ctx context.Context, a *app.App) error {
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

			defs, err := workflow.Discover(homeDir, projectDir)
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

func (s *rootState) watchWorkflowExec(ctx context.Context, a *app.App, errOut io.Writer, fn func() (domain.WorkflowRun, error)) (domain.WorkflowRun, error) {
	stopWatching := s.watchRequests(ctx, a, errOut, everyThread)
	defer stopWatching()
	run, err := fn()
	return run, errors.Join(err, a.Drain(ctx))
}

func (s *rootState) writeWorkflowRunResult(
	cmd *cobra.Command,
	a *app.App,
	run domain.WorkflowRun,
	detailRunID domain.WorkflowRunID,
	runErr error,
	requireRunID bool,
	header string,
) error {
	detail, _, _ := a.Workflows().GetRun(context.Background(), detailRunID)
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

func newWorkflowRunCmd(st *rootState) *cobra.Command {
	var (
		projectFlag string
		inputPairs  []string
		dedupeKey   string
	)

	cmd := &cobra.Command{
		Use:   "run <name-or-yaml-path>",
		Short: "Start a durable workflow by definition name or YAML file path",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.withWriter(cmd, func(ctx context.Context, a *app.App) error {
				project, err := resolveProjectForFlag(ctx, a, projectFlag, true)
				if err != nil {
					return err
				}
				def, found, err := workflow.FindByNameOrPath(a.Config().HomeDir, project.WorkspaceRoot, args[0])
				if err != nil {
					return err
				}
				if !found {
					return fmt.Errorf("workflow definition %q not found (searched %s/workflows and %s/.xocode/workflows)",
						args[0], a.Config().HomeDir, project.WorkspaceRoot)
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

				run, runErr := st.watchWorkflowExec(ctx, a, cmd.ErrOrStderr(), func() (domain.WorkflowRun, error) {
					return a.Workflows().Start(ctx, def, project.ID, project.WorkspaceRoot, inputs, dedupeKey)
				})
				header := fmt.Sprintf("Workflow run %s (%s): %s", run.ID, run.WorkflowName, run.Status)
				return st.writeWorkflowRunResult(cmd, a, run, run.ID, runErr, true, header)
			})
		},
	}

	cmd.Flags().StringVar(&projectFlag, "project", "", "Project ID, path, or title (default: current directory)")
	cmd.Flags().StringArrayVar(&inputPairs, "input", nil, "Workflow input in key=value format (repeatable)")
	cmd.Flags().StringVar(&dedupeKey, "key", "", "Optional idempotency/deduplication key")
	return cmd
}

func newWorkflowListCmd(st *rootState) *cobra.Command {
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
			return st.withReader(cmd, func(ctx context.Context, a *app.App) error {
				projectID, err := resolveOptionalProjectID(ctx, a, projectFlag)
				if err != nil {
					return err
				}
				runs, err := a.Workflows().ListRuns(ctx, store.WorkflowRunFilter{
					ProjectID: projectID,
					Status:    status,
				})
				if err != nil {
					return err
				}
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
	cmd.Flags().StringVar(&statusFlag, "status", "", "Filter by run status (running, paused, waiting, completed, failed, cancelled)")
	return cmd
}

func newWorkflowShowCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:   "show <run-id>",
		Short: "Show a workflow run, its checkpointed steps, and asks",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.withReader(cmd, func(ctx context.Context, a *app.App) error {
				runID, err := resolveWorkflowRunID(ctx, a, args[0])
				if err != nil {
					return err
				}
				detail, ok, err := a.Workflows().GetRun(ctx, runID)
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
	var runFlag string

	cmd := &cobra.Command{
		Use:   "asks",
		Short: "List pending human approval/decision ask gates",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.withReader(cmd, func(ctx context.Context, a *app.App) error {
				var runID domain.WorkflowRunID
				if trimmed := strings.TrimSpace(runFlag); trimmed != "" {
					var err error
					runID, err = resolveWorkflowRunID(ctx, a, trimmed)
					if err != nil {
						return err
					}
				}
				asks, err := a.Workflows().ListOpenAsks(ctx, runID)
				if err != nil {
					return err
				}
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

	cmd.Flags().StringVar(&runFlag, "run", "", "Filter pending asks by workflow run ID")
	return cmd
}

func newWorkflowAnswerCmd(st *rootState) *cobra.Command {
	var (
		choiceFlag string
		reasonFlag string
		textFlag   string
		resumeFlag bool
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

			return st.withWriter(cmd, func(ctx context.Context, a *app.App) error {
				runID, err := resolveWorkflowRunID(ctx, a, args[0])
				if err != nil {
					return err
				}
				detail, ok, err := a.Workflows().GetRun(ctx, runID)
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

				ask, err := a.Workflows().AnswerAsk(ctx, runID, askID, workflow.AskAnswer{
					Choice: choice,
					Reason: reason,
				})
				if err != nil {
					return errors.Join(err, a.Drain(ctx))
				}

				var resumedRun *domain.WorkflowRun
				var resumeErr error
				if resumeFlag {
					r, rerr := st.watchWorkflowExec(ctx, a, cmd.ErrOrStderr(), func() (domain.WorkflowRun, error) {
						return a.Workflows().Resume(ctx, runID)
					})
					if r.ID != "" {
						resumedRun = &r
					}
					resumeErr = rerr
				} else {
					resumeErr = a.Drain(ctx)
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
					if detail, ok, derr := a.Workflows().GetRun(context.Background(), runID); derr == nil && ok {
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
	)

	cmd := &cobra.Command{
		Use:   "signal",
		Short: "Wake a waiting workflow step with a JSON value and resume its run",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			var value any
			if err := json.Unmarshal([]byte(valueFlag), &value); err != nil {
				return fmt.Errorf("parse --value as JSON: %w", err)
			}
			return st.withWriter(cmd, func(ctx context.Context, a *app.App) error {
				projectID, err := resolveOptionalProjectID(ctx, a, projectFlag)
				if err != nil {
					return err
				}
				wait, err := a.Workflows().FindOpenWait(ctx, projectID, workflow.SignalAddress{
					RunID:    domain.WorkflowRunID(runFlag),
					Wait:     waitFlag,
					Workflow: workflowFlag,
					Channel:  channelFlag,
				})
				if err != nil {
					return err
				}
				run, runErr := st.watchWorkflowExec(ctx, a, cmd.ErrOrStderr(), func() (domain.WorkflowRun, error) {
					return a.Workflows().Signal(ctx, wait, value)
				})
				header := fmt.Sprintf("Signalled %q on workflow run %s: %s", wait.Step.Name, run.ID, run.Status)
				return st.writeWorkflowRunResult(cmd, a, run, wait.Run.ID, runErr, false, header)
			})
		},
	}

	cmd.Flags().StringVar(&projectFlag, "project", "", "Only signal runs in this project ID, path, or title")
	cmd.Flags().StringVar(&runFlag, "run", "", "Workflow run ID, used with --wait")
	cmd.Flags().StringVar(&waitFlag, "wait", "", "Waiting step in the run")
	cmd.Flags().StringVar(&workflowFlag, "workflow", "", "Workflow name, used with --channel")
	cmd.Flags().StringVar(&channelFlag, "channel", "", "Channel the wait step listens on")
	cmd.Flags().StringVar(&valueFlag, "value", "", `JSON value for the step, or {"choice":"...","reason":"..."} for a question`)
	_ = cmd.MarkFlagRequired("value")
	return cmd
}

func newWorkflowWithdrawCmd(st *rootState) *cobra.Command {
	var reason string

	cmd := &cobra.Command{
		Use:   "withdraw <run-id> <ask-step>",
		Short: "End an open workflow question unanswered and resume its run",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.withWriter(cmd, func(ctx context.Context, a *app.App) error {
				runID, err := resolveWorkflowRunID(ctx, a, args[0])
				if err != nil {
					return err
				}
				wait, err := a.Workflows().FindOpenWait(ctx, "", workflow.SignalAddress{RunID: runID, Wait: args[1]})
				if err != nil {
					return err
				}
				run, runErr := st.watchWorkflowExec(ctx, a, cmd.ErrOrStderr(), func() (domain.WorkflowRun, error) {
					return a.Workflows().Withdraw(ctx, wait, reason)
				})
				header := fmt.Sprintf("Withdrew %q on workflow run %s: %s", args[1], run.ID, run.Status)
				return st.writeWorkflowRunResult(cmd, a, run, runID, runErr, false, header)
			})
		},
	}

	cmd.Flags().StringVar(&reason, "reason", "", "Optional reason recorded on the question")
	return cmd
}

func newWorkflowResumeCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:   "resume <run-id>",
		Short: "Resume a paused, interrupted, or failed workflow run from its last checkpointed step",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.withWriter(cmd, func(ctx context.Context, a *app.App) error {
				runID, err := resolveWorkflowRunID(ctx, a, args[0])
				if err != nil {
					return err
				}
				run, runErr := st.watchWorkflowExec(ctx, a, cmd.ErrOrStderr(), func() (domain.WorkflowRun, error) {
					return a.Workflows().Resume(ctx, runID)
				})
				header := fmt.Sprintf("Workflow run %s: %s", run.ID, run.Status)
				return st.writeWorkflowRunResult(cmd, a, run, runID, runErr, false, header)
			})
		},
	}
}

func newWorkflowCancelCmd(st *rootState) *cobra.Command {
	var reason string

	cmd := &cobra.Command{
		Use:   "cancel <run-id>",
		Short: "Cancel an active or paused workflow run",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.withController(cmd, func(ctx context.Context, a *app.App) error {
				runID, err := resolveWorkflowRunID(ctx, a, args[0])
				if err != nil {
					return err
				}
				run, err := a.CancelWorkflow(ctx, runID, reason)
				if err = errors.Join(err, a.Drain(ctx)); err != nil {
					return err
				}
				return st.writeResult(cmd, run, "Cancelled workflow run %s (%s)\n", run.ID, run.Detail)
			})
		},
	}

	cmd.Flags().StringVar(&reason, "reason", "", "Optional cancellation reason")
	return cmd
}

var validWorkflowStatuses = []domain.WorkflowRunStatus{
	domain.WorkflowRunRunning, domain.WorkflowRunWaiting, domain.WorkflowRunPaused,
	domain.WorkflowRunCompleted, domain.WorkflowRunFailed, domain.WorkflowRunCancelled,
}

func validateWorkflowRunStatus(raw string) (domain.WorkflowRunStatus, error) {
	status := domain.WorkflowRunStatus(strings.ToLower(strings.TrimSpace(raw)))
	if status == "" || slices.Contains(validWorkflowStatuses, status) {
		return status, nil
	}
	return "", fmt.Errorf("invalid --status %q (expected running, waiting, paused, completed, failed, or cancelled)", raw)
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
