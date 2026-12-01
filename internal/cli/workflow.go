package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/store"
	"github.com/tyk-swe/xocode/internal/workflow"
)

func newWorkflowCmd(st *rootState) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "workflow",
		Short: "Discover, run, inspect, answer, resume, and cancel durable workflows",
	}

	cmd.AddCommand(
		newWorkflowDefsCmd(st),
		newWorkflowRunCmd(st),
		newWorkflowListCmd(st),
		newWorkflowShowCmd(st),
		newWorkflowAsksCmd(st),
		newWorkflowAnswerCmd(st),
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
			ctx := cmd.Context()
			homeDir, err := st.effectiveHomeDir()
			if err != nil {
				return err
			}

			projectDir := ""
			if strings.TrimSpace(projectFlag) != "" {
				a, err := st.openReader(ctx)
				if err != nil {
					return err
				}
				defer func() { _ = a.Close(context.Background()) }()
				if p, err := a.ResolveProject(ctx, projectFlag); err == nil {
					projectDir = p.WorkspaceRoot
				} else {
					projectDir = projectFlag
				}
			} else if cwd, err := os.Getwd(); err == nil {
				projectDir = cwd
			}

			defs, err := workflow.Discover(homeDir, projectDir)
			if err != nil {
				return err
			}
			if defs == nil {
				defs = []workflow.Definition{}
			}
			if st.asJSON {
				return st.writeJSON(cmd, defs)
			}
			if len(defs) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "No workflow definitions found.")
				return nil
			}

			tw := newTabWriter(cmd.OutOrStdout())
			fmt.Fprintln(tw, "NAME\tVERSION\tSTEPS\tSOURCE\tDESCRIPTION")
			for _, d := range defs {
				fmt.Fprintf(tw, "%s\t%d\t%d\t%s\t%s\n",
					d.Name, d.Version, len(d.Steps), d.SourcePath, truncateText(d.Description, 50))
			}
			return tw.Flush()
		},
	}

	cmd.Flags().StringVar(&projectFlag, "project", "", "Project ID, path, or title (default: current directory)")
	return cmd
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
			ctx := cmd.Context()
			a, err := st.openApp(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = a.Close(context.Background()) }()

			project, err := resolveProjectForFlag(ctx, a, projectFlag, true)
			if err != nil {
				return err
			}

			def, found, err := workflow.FindByName(a.Config().HomeDir, project.WorkspaceRoot, args[0])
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

			stopWatching := st.watchRequests(ctx, a, cmd.ErrOrStderr(), everyThread)
			run, startErr := a.Workflows().Start(ctx, def, project.ID, project.WorkspaceRoot, inputs, dedupeKey)
			runErr := errors.Join(startErr, a.Drain(ctx))
			stopWatching()
			detail, _, _ := a.Workflows().GetRun(context.Background(), run.ID)

			if st.asJSON && run.ID != "" {
				payload := map[string]any{
					"run":   run,
					"steps": detail.Steps,
					"asks":  detail.Asks,
				}
				if runErr != nil {
					payload["error"] = runErr.Error()
				}
				_ = st.writeJSON(cmd, payload)
				return runErr
			}

			if run.ID != "" {
				out := cmd.OutOrStdout()
				fmt.Fprintf(out, "Workflow run %s (%s): %s\n", run.ID, run.WorkflowName, run.Status)
				if run.Detail != "" {
					fmt.Fprintf(out, "Detail: %s\n", run.Detail)
				}
				printPendingWorkflowAsks(out, st.invocation(), run.ID, detail.Asks)
			}
			return runErr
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

			ctx := cmd.Context()
			a, err := st.openReader(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = a.Close(context.Background()) }()

			filter := store.WorkflowRunFilter{
				Status: status,
			}
			if strings.TrimSpace(projectFlag) != "" {
				p, err := a.ResolveProject(ctx, projectFlag)
				if err != nil {
					return err
				}
				filter.ProjectID = p.ID
			}

			runs, err := a.Workflows().ListRuns(ctx, filter)
			if err != nil {
				return err
			}
			if runs == nil {
				runs = []domain.WorkflowRun{}
			}
			if st.asJSON {
				return st.writeJSON(cmd, runs)
			}
			if len(runs) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "No workflow runs found.")
				return nil
			}

			tw := newTabWriter(cmd.OutOrStdout())
			fmt.Fprintln(tw, "RUN ID\tWORKFLOW\tSTATUS\tSTEP\tTITLE")
			for _, r := range runs {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\n",
					r.ID, r.WorkflowName, r.Status, r.CurrentStep, truncateText(r.Title, 50))
			}
			return tw.Flush()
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
			ctx := cmd.Context()
			a, err := st.openReader(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = a.Close(context.Background()) }()

			runID := domain.WorkflowRunID(args[0])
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
			ctx := cmd.Context()
			a, err := st.openReader(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = a.Close(context.Background()) }()

			asks, err := a.Workflows().ListOpenAsks(ctx, domain.WorkflowRunID(strings.TrimSpace(runFlag)))
			if err != nil {
				return err
			}
			if asks == nil {
				asks = []domain.WorkflowAsk{}
			}
			if st.asJSON {
				return st.writeJSON(cmd, asks)
			}
			if len(asks) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "No pending workflow asks.")
				return nil
			}

			tw := newTabWriter(cmd.OutOrStdout())
			fmt.Fprintln(tw, "ASK ID\tRUN ID\tSTEP\tCHOICES\tQUESTION")
			for _, ask := range asks {
				var choices []string
				for _, c := range ask.Choices {
					choices = append(choices, c.Value)
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n",
					ask.ID, ask.WorkflowRunID, ask.StepName, strings.Join(choices, ","), truncateText(ask.Question, 60))
			}
			return tw.Flush()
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

			ctx := cmd.Context()
			a, err := st.openApp(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = a.Close(context.Background()) }()

			runID := domain.WorkflowRunID(args[0])
			askID := domain.WorkflowAskID(args[1])

			ask, err := a.Workflows().AnswerAsk(ctx, runID, askID, workflow.AskAnswer{
				Choice: choice,
				Reason: reason,
			})
			if err != nil {
				return errors.Join(err, st.drain(ctx, a))
			}

			var resumedRun *domain.WorkflowRun
			var resumeErr error
			if resumeFlag {
				stopWatching := st.watchRequests(ctx, a, cmd.ErrOrStderr(), everyThread)
				r, rerr := a.Workflows().Resume(ctx, runID)
				if r.ID != "" {
					resumedRun = &r
				}
				resumeErr = errors.Join(rerr, a.Drain(ctx))
				stopWatching()
			} else {
				resumeErr = st.drain(ctx, a)
			}

			if st.asJSON {
				payload := map[string]any{
					"ask": ask,
				}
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
		},
	}

	cmd.Flags().StringVar(&choiceFlag, "choice", "", "Selected choice value")
	cmd.Flags().StringVar(&reasonFlag, "reason", "", "Optional rationale or comment")
	cmd.Flags().StringVar(&textFlag, "text", "", "Free-text answer (used as choice if --choice omitted, else reason)")
	cmd.Flags().BoolVar(&resumeFlag, "resume", false, "Immediately resume the workflow run after answering")
	return cmd
}

func newWorkflowResumeCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:   "resume <run-id>",
		Short: "Resume a paused, interrupted, or failed workflow run from its last checkpointed step",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			a, err := st.openApp(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = a.Close(context.Background()) }()

			runID := domain.WorkflowRunID(args[0])
			stopWatching := st.watchRequests(ctx, a, cmd.ErrOrStderr(), everyThread)
			run, resumeErr := a.Workflows().Resume(ctx, runID)
			runErr := errors.Join(resumeErr, a.Drain(ctx))
			stopWatching()
			detail, _, _ := a.Workflows().GetRun(context.Background(), runID)

			if st.asJSON {
				payload := map[string]any{
					"run":   run,
					"steps": detail.Steps,
					"asks":  detail.Asks,
				}
				if runErr != nil {
					payload["error"] = runErr.Error()
				}
				_ = st.writeJSON(cmd, payload)
				return runErr
			}

			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "Workflow run %s: %s\n", run.ID, run.Status)
			if run.Detail != "" {
				fmt.Fprintf(out, "Detail: %s\n", run.Detail)
			}
			printPendingWorkflowAsks(out, st.invocation(), run.ID, detail.Asks)
			return runErr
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
			ctx := cmd.Context()
			a, err := st.openController(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = a.Close(context.Background()) }()

			runID := domain.WorkflowRunID(args[0])
			run, err := a.CancelWorkflow(ctx, runID, reason)
			if err = errors.Join(err, st.drain(ctx, a)); err != nil {
				return err
			}

			if st.asJSON {
				return st.writeJSON(cmd, run)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Cancelled workflow run %s (%s)\n", run.ID, run.Detail)
			return nil
		},
	}

	cmd.Flags().StringVar(&reason, "reason", "", "Optional cancellation reason")
	return cmd
}

func validateWorkflowRunStatus(raw string) (domain.WorkflowRunStatus, error) {
	status := domain.WorkflowRunStatus(strings.ToLower(strings.TrimSpace(raw)))
	if status == "" {
		return "", nil
	}
	switch status {
	case domain.WorkflowRunRunning,
		domain.WorkflowRunWaiting,
		domain.WorkflowRunPaused,
		domain.WorkflowRunCompleted,
		domain.WorkflowRunFailed,
		domain.WorkflowRunCancelled:
		return status, nil
	default:
		return "", fmt.Errorf("invalid --status %q (expected running, waiting, paused, completed, failed, or cancelled)", raw)
	}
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
