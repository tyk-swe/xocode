package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/store"
)

func newThreadCmd(st *rootState) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "thread",
		Short: "Create, message, inspect, fork, and control agent threads",
	}

	cmd.AddCommand(
		newThreadStartCmd(st),
		newThreadSendCmd(st),
		newThreadListCmd(st),
		newThreadShowCmd(st),
		newThreadForkCmd(st),
		newThreadSwitchProviderCmd(st),
		newThreadStopCmd(st),
		newThreadApproveCmd(st),
		newThreadAnswerCmd(st),
		newThreadDeleteCmd(st),
	)
	return cmd
}

func newThreadStartCmd(st *rootState) *cobra.Command {
	var (
		projectFlag     string
		providerFlag    string
		modelFlag       string
		effortFlag      string
		fastFlag        bool
		modeFlag        string
		interactionFlag string
		useWorktree     bool
		branchFlag      string
		baseBranchFlag  string
		titleFlag       string
		waitFlag        bool
	)

	cmd := &cobra.Command{
		Use:   "start [prompt]",
		Short: "Start a new coding-agent thread (optionally with an initial prompt)",
		RunE: func(cmd *cobra.Command, args []string) error {
			effort, err := normalizeEffortFlag(effortFlag)
			if err != nil {
				return err
			}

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

			modelSel, err := a.ResolveModelSelection(&project, domain.ProviderInstanceID(providerFlag), modelFlag)
			if err != nil {
				return err
			}
			modelSel = applyModelOptionFlags(modelSel, effort, cmd.Flags().Changed("fast"), fastFlag)

			runtimeMode := domain.RuntimeMode(strings.TrimSpace(modeFlag))
			if runtimeMode != "" && !domain.ValidRuntimeMode(runtimeMode) {
				return fmt.Errorf("invalid runtime mode %q", runtimeMode)
			}
			if runtimeMode == "" {
				runtimeMode = a.Config().Defaults.RuntimeMode
			}

			interactionMode := domain.InteractionMode(strings.TrimSpace(interactionFlag))
			if interactionMode != "" && !domain.ValidInteractionMode(interactionMode) {
				return fmt.Errorf("invalid interaction mode %q", interactionMode)
			}
			if interactionMode == "" {
				interactionMode = a.Config().Defaults.InteractionMode
			}

			prompt := strings.TrimSpace(strings.Join(args, " "))
			var initMsg *domain.InitialMessageInput
			if prompt != "" {
				initMsg = &domain.InitialMessageInput{
					MessageID: domain.NewMessageID(),
					Text:      prompt,
				}
			}

			title := strings.TrimSpace(titleFlag)
			if title == "" && prompt != "" {
				title = truncateText(prompt, 60)
			}

			proj, err := a.Engine().CreateThread(ctx, orchestrator.CreateThreadInput{
				CommandID:       domain.NewCommandID(),
				ProjectID:       project.ID,
				Title:           title,
				ModelSelection:  modelSel,
				RuntimeMode:     runtimeMode,
				InteractionMode: interactionMode,
				CreateWorktree:  useWorktree,
				Branch:          branchFlag,
				BaseBranch:      baseBranchFlag,
				CreatedBy:       domain.ActorUser,
				CreationSource:  domain.CreationSourceCLI,
				InitialMessage:  initMsg,
			})
			if err != nil {
				return err
			}

			var runResult *domain.Run
			if waitFlag && len(proj.Runs) > 0 {
				runID := proj.Runs[len(proj.Runs)-1].ID
				stopWatching := st.watchRequests(ctx, a, cmd.ErrOrStderr(), threadAndSubagents(proj.Thread.ID))
				finalRun, err := a.Engine().WaitForRun(ctx, proj.Thread.ID, runID)
				stopWatching()
				if err != nil {
					return err
				}
				runResult = &finalRun
				if updated, ok, err := a.Engine().GetThreadProjection(ctx, proj.Thread.ID); err == nil && ok {
					proj = updated
				}
			}

			if st.asJSON {
				payload := map[string]any{
					"thread":     proj.Thread,
					"projection": proj,
				}
				if runResult != nil {
					payload["run"] = runResult
				}
				return st.writeJSON(cmd, payload)
			}

			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "Thread %s created (%s, provider=%s", proj.Thread.ID, proj.Thread.Title, proj.Thread.ProviderInstanceID)
			if proj.Thread.ModelSelection.Model != "" {
				fmt.Fprintf(out, ", model=%s", proj.Thread.ModelSelection.Model)
			}
			if eff, ok := proj.Thread.ModelSelection.Options["effort"].(string); ok && strings.TrimSpace(eff) != "" {
				fmt.Fprintf(out, ", effort=%s", eff)
			}
			if fast, ok := proj.Thread.ModelSelection.Options["fastMode"].(bool); ok && fast {
				fmt.Fprintf(out, ", fast=true")
			}
			if proj.Thread.WorktreePath != "" {
				fmt.Fprintf(out, ", worktree=%s", proj.Thread.WorktreePath)
			}
			fmt.Fprintln(out, ")")

			if runResult != nil {
				fmt.Fprintf(out, "Run %s status: %s\n", runResult.ID, runResult.Status)
				if reply := latestAssistantMessage(proj, &runResult.ID); reply != "" {
					fmt.Fprintf(out, "\n%s\n", reply)
				}
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&projectFlag, "project", "", "Project ID, workspace path, or title (default: current directory)")
	cmd.Flags().StringVar(&providerFlag, "provider", "", "Provider instance ID (e.g. claude, codex, or custom ACP ID)")
	cmd.Flags().StringVar(&modelFlag, "model", "", "Model ID to use for the thread")
	cmd.Flags().StringVar(&effortFlag, "effort", "", "Reasoning effort level (low, medium, high, xhigh, max, ultra, ultrathink)")
	cmd.Flags().BoolVar(&fastFlag, "fast", false, "Enable fast mode / priority service tier when supported")
	cmd.Flags().StringVar(&modeFlag, "mode", "", "Runtime permission mode (approval-required, auto-accept-edits, auto, full-access)")
	cmd.Flags().StringVar(&interactionFlag, "interaction", "", "Interaction mode (default, plan)")
	cmd.Flags().BoolVar(&useWorktree, "worktree", false, "Isolate thread in a dedicated Git worktree")
	cmd.Flags().StringVar(&branchFlag, "branch", "", "Branch name when creating a worktree")
	cmd.Flags().StringVar(&baseBranchFlag, "base", "", "Base Git ref when creating a worktree")
	cmd.Flags().StringVar(&titleFlag, "title", "", "Optional thread title")
	cmd.Flags().BoolVar(&waitFlag, "wait", false, "Wait for the initial turn (and post-turn checkpoint) to complete")
	return cmd
}

func newThreadSendCmd(st *rootState) *cobra.Command {
	var (
		modelFlag  string
		effortFlag string
		fastFlag   bool
		steerFlag  bool
		queueFlag  bool
		waitFlag   bool
	)

	cmd := &cobra.Command{
		Use:   "send <thread-id> <message>",
		Short: "Send a message to an existing thread",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			effort, err := normalizeEffortFlag(effortFlag)
			if err != nil {
				return err
			}

			ctx := cmd.Context()
			a, err := st.openSender(ctx, steerFlag || queueFlag)
			if err != nil {
				return err
			}
			defer func() { _ = a.Close(context.Background()) }()

			threadID := domain.ThreadID(args[0])
			text := strings.TrimSpace(strings.Join(args[1:], " "))
			if text == "" {
				return fmt.Errorf("message must not be empty")
			}

			var modelSelOverride *domain.ModelSelection
			fastChanged := cmd.Flags().Changed("fast")
			trimmedModel := strings.TrimSpace(modelFlag)
			if trimmedModel != "" || effort != "" || fastChanged {
				existingProj, ok, err := a.Engine().GetThreadProjection(ctx, threadID)
				if err != nil {
					return err
				}
				if !ok {
					return fmt.Errorf("%w: %s", orchestrator.ErrThreadNotFound, threadID)
				}
				updatedSel := cloneModelSelection(existingProj.Thread.ModelSelection)
				if updatedSel.InstanceID == "" {
					updatedSel.InstanceID = existingProj.Thread.ProviderInstanceID
				}
				if trimmedModel != "" {
					updatedSel.Model = trimmedModel
				}
				updatedSel = applyModelOptionFlags(updatedSel, effort, fastChanged, fastFlag)
				if _, err := a.Submit(ctx, domain.ThreadModelSelectionSetCommand{
					BaseCommand: domain.BaseCommand{
						CommandID: domain.NewCommandID(),
						ThreadID:  threadID,
						Type:      domain.CmdThreadModelSelectionSet,
					},
					ModelSelection: updatedSel,
				}); err != nil {
					return err
				}
				modelSelOverride = &updatedSel
			}

			modeType := domain.DispatchStartImmediately
			deliveryIntent := "auto"
			explicitQueue := false
			if steerFlag {
				modeType = domain.DispatchSteerActive
				deliveryIntent = "steer"
			} else if queueFlag {
				modeType = domain.DispatchQueueAfterActive
				explicitQueue = true
			}

			res, err := a.SendMessage(ctx, domain.MessageDispatchCommand{
				BaseCommand: domain.BaseCommand{
					CommandID: domain.NewCommandID(),
					ThreadID:  threadID,
					Type:      domain.CmdMessageDispatch,
				},
				MessageID:      domain.NewMessageID(),
				Text:           text,
				ModelSelection: modelSelOverride,
				DispatchMode:   domain.DispatchMode{Type: modeType},
				DeliveryIntent: deliveryIntent,
				ExplicitQueue:  explicitQueue,
				CreatedBy:      domain.ActorUser,
				CreationSource: domain.CreationSourceCLI,
			})
			if err != nil {
				return err
			}

			var runResult *domain.Run
			var proj *domain.ThreadProjection
			if waitFlag && res.RunID != nil {
				stopWatching := st.watchRequests(ctx, a, cmd.ErrOrStderr(), threadAndSubagents(threadID))
				finalRun, finalProj, err := a.WaitForSentMessage(ctx, threadID, res)
				stopWatching()
				if err != nil {
					return err
				}
				runResult, proj = &finalRun, &finalProj
			}

			if st.asJSON {
				payload := map[string]any{
					"threadId":     threadID,
					"messageId":    res.MessageID,
					"dispatchMode": res.DispatchMode,
					"runId":        res.RunID,
					"receipt":      res.Receipt,
				}
				if modelSelOverride != nil {
					payload["modelSelection"] = modelSelOverride
				}
				if runResult != nil {
					payload["run"] = runResult
				}
				if proj != nil {
					payload["projection"] = proj
				}
				return st.writeJSON(cmd, payload)
			}

			out := cmd.OutOrStdout()
			if res.RunID != nil {
				fmt.Fprintf(out, "Sent message %s to thread %s (mode=%s, run=%s)\n", res.MessageID, threadID, res.DispatchMode.Type, *res.RunID)
			} else {
				fmt.Fprintf(out, "Sent message %s to thread %s (mode=%s)\n", res.MessageID, threadID, res.DispatchMode.Type)
			}
			if runResult != nil {
				fmt.Fprintf(out, "Run %s status: %s\n", runResult.ID, runResult.Status)
				if proj != nil {
					if reply := latestAssistantMessage(*proj, &runResult.ID); reply != "" {
						fmt.Fprintf(out, "\n%s\n", reply)
					}
				}
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&modelFlag, "model", "", "Switch model ID before dispatching this turn")
	cmd.Flags().StringVar(&effortFlag, "effort", "", "Reasoning effort level (low, medium, high, xhigh, max, ultra, ultrathink)")
	cmd.Flags().BoolVar(&fastFlag, "fast", false, "Enable fast mode / priority service tier when supported")
	cmd.Flags().BoolVar(&steerFlag, "steer", false, "Steer an actively running turn instead of queuing")
	cmd.Flags().BoolVar(&queueFlag, "queue", false, "Explicitly queue message after active run")
	cmd.Flags().BoolVar(&waitFlag, "wait", false, "Wait for the resulting run to reach a terminal state")
	return cmd
}

func normalizeEffortFlag(raw string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	if v == "" {
		return "", nil
	}
	switch v {
	case "none", "minimal", "low", "medium", "high", "xhigh", "max", "ultra", "ultrathink":
		return v, nil
	default:
		return "", fmt.Errorf("invalid --effort %q (expected one of low, medium, high, xhigh, max, ultra, ultrathink)", raw)
	}
}

func cloneModelSelection(sel domain.ModelSelection) domain.ModelSelection {
	out := sel
	if len(sel.Options) > 0 {
		opts := make(map[string]any, len(sel.Options))
		for k, v := range sel.Options {
			opts[k] = v
		}
		out.Options = opts
	}
	return out
}

func applyModelOptionFlags(sel domain.ModelSelection, effort string, fastChanged bool, fast bool) domain.ModelSelection {
	out := cloneModelSelection(sel)
	if effort == "" && !fastChanged {
		return out
	}
	if out.Options == nil {
		out.Options = make(map[string]any, 2)
	}
	if effort != "" {
		out.Options["effort"] = effort
	}
	if fastChanged {
		out.Options["fastMode"] = fast
		delete(out.Options, "serviceTier")
	}
	return out
}

func newThreadListCmd(st *rootState) *cobra.Command {
	var (
		projectFlag string
		includeAll  bool
	)

	cmd := &cobra.Command{
		Use:   "list",
		Short: "List threads",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			a, err := st.openReader(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = a.Close(context.Background()) }()

			filter := store.ThreadListFilter{
				IncludeArchived: includeAll,
			}
			if strings.TrimSpace(projectFlag) != "" {
				p, err := a.ResolveProject(ctx, projectFlag)
				if err != nil {
					return err
				}
				filter.ProjectID = p.ID
			}

			shells, err := a.Engine().ListThreadShells(ctx, filter)
			if err != nil {
				return err
			}
			if shells == nil {
				shells = []domain.ThreadShell{}
			}
			if st.asJSON {
				return st.writeJSON(cmd, shells)
			}
			if len(shells) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "No threads found.")
				return nil
			}

			tw := newTabWriter(cmd.OutOrStdout())
			fmt.Fprintln(tw, "ID\tSTATUS\tPROVIDER\tMODEL\tCHECKPOINTS\tTITLE")
			for _, s := range shells {
				status := string(s.Status)
				if s.ArchivedAt != nil {
					status += " (archived)"
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%s\n",
					s.ID, status, s.ProviderInstanceID, s.ModelSelection.Model, s.CheckpointCount, truncateText(s.Title, 50))
			}
			return tw.Flush()
		},
	}

	cmd.Flags().StringVar(&projectFlag, "project", "", "Filter by project ID, path, or title")
	cmd.Flags().BoolVar(&includeAll, "all", false, "Include archived threads")
	return cmd
}

func newThreadShowCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:   "show <thread-id>",
		Short: "Show full thread state, runs, messages, checkpoints, and pending requests",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			a, err := st.openReader(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = a.Close(context.Background()) }()

			tid := domain.ThreadID(args[0])
			proj, ok, err := a.Engine().GetThreadProjection(ctx, tid)
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("%w: %s", orchestrator.ErrThreadNotFound, tid)
			}

			if st.asJSON {
				return st.writeJSON(cmd, proj)
			}

			out := cmd.OutOrStdout()
			shell := domain.BuildThreadShell(proj)
			fmt.Fprintf(out, "Thread:      %s\n", proj.Thread.ID)
			fmt.Fprintf(out, "Title:       %s\n", proj.Thread.Title)
			fmt.Fprintf(out, "Project:     %s\n", proj.Thread.ProjectID)
			fmt.Fprintf(out, "Status:      %s\n", shell.Status)
			fmt.Fprintf(out, "Provider:    %s (%s)\n", proj.Thread.ProviderInstanceID, proj.Thread.ModelSelection.Model)
			fmt.Fprintf(out, "Modes:       runtime=%s, interaction=%s\n", proj.Thread.RuntimeMode, proj.Thread.InteractionMode)
			if proj.Thread.WorktreePath != "" {
				fmt.Fprintf(out, "Worktree:    %s (branch=%s)\n", proj.Thread.WorktreePath, proj.Thread.Branch)
			}
			if proj.Thread.ForkedFrom != nil {
				fmt.Fprintf(out, "Forked From: %s (%s)\n", proj.Thread.ForkedFrom.ThreadID, proj.Thread.ForkedFrom.Type)
			}

			if len(proj.Runs) > 0 {
				fmt.Fprintf(out, "\nRuns (%d):\n", len(proj.Runs))
				for _, r := range proj.Runs {
					cp := ""
					if r.CheckpointID != nil {
						cp = fmt.Sprintf(" checkpoint=%s", *r.CheckpointID)
					}
					fmt.Fprintf(out, "  #%d %s [%s]%s\n", r.Ordinal, r.ID, r.Status, cp)
				}
			}

			if len(proj.RuntimeRequests) > 0 {
				fmt.Fprintf(out, "\nRuntime Requests (%d):\n", len(proj.RuntimeRequests))
				for _, req := range proj.RuntimeRequests {
					fmt.Fprintf(out, "  %s [%s] kind=%s prompt=%q\n", req.ID, req.Status, req.Kind, truncateText(req.Prompt, 80))
				}
			}

			if len(proj.Checkpoints) > 0 {
				fmt.Fprintf(out, "\nCheckpoints (%d):\n", len(proj.Checkpoints))
				for _, cp := range proj.Checkpoints {
					sha := cp.CommitSHA
					if len(sha) > 10 {
						sha = sha[:10]
					}
					fmt.Fprintf(out, "  #%d %s [%s] %s (%s)\n", cp.OrdinalWithinScope, cp.ID, cp.Status, sha, cp.Ref)
				}
			}

			if len(proj.Messages) > 0 {
				fmt.Fprintf(out, "\nMessages (%d):\n", len(proj.Messages))
				for _, m := range proj.Messages {
					fmt.Fprintf(out, "  [%s] %s\n", m.Role, m.Text)
				}
			}
			return nil
		},
	}
}

func newThreadForkCmd(st *rootState) *cobra.Command {
	var (
		runFlag        string
		checkpointFlag string
		providerFlag   string
		modelFlag      string
		titleFlag      string
	)

	cmd := &cobra.Command{
		Use:   "fork <thread-id>",
		Short: "Fork a thread from its latest stable point, a run, or a checkpoint",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			a, err := st.openApp(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = a.Close(context.Background()) }()

			sourceID := domain.ThreadID(args[0])
			sourcePoint := domain.ThreadForkSourcePoint{Type: "latest_stable"}
			if strings.TrimSpace(runFlag) != "" {
				sourcePoint = domain.ThreadForkSourcePoint{
					Type:  "run",
					RunID: domain.RunID(strings.TrimSpace(runFlag)),
				}
			} else if strings.TrimSpace(checkpointFlag) != "" {
				sourcePoint = domain.ThreadForkSourcePoint{
					Type:         "checkpoint",
					CheckpointID: domain.CheckpointID(strings.TrimSpace(checkpointFlag)),
				}
			}

			var modelSel *domain.ModelSelection
			if strings.TrimSpace(providerFlag) != "" || strings.TrimSpace(modelFlag) != "" {
				srcProj, ok, err := a.Engine().GetThreadProjection(ctx, sourceID)
				if err != nil {
					return err
				}
				if !ok {
					return fmt.Errorf("%w: %s", orchestrator.ErrThreadNotFound, sourceID)
				}
				instID := domain.ProviderInstanceID(strings.TrimSpace(providerFlag))
				if instID == "" {
					instID = srcProj.Thread.ProviderInstanceID
				}
				resolved, err := a.ResolveModelSelection(nil, instID, modelFlag)
				if err != nil {
					return err
				}
				modelSel = &resolved
			}

			res, err := a.Engine().ForkThread(ctx, domain.ThreadForkCommand{
				BaseCommand: domain.BaseCommand{
					CommandID: domain.NewCommandID(),
					ThreadID:  sourceID,
					Type:      domain.CmdThreadFork,
				},
				SourceThreadID: sourceID,
				TargetThreadID: domain.NewThreadID(),
				SourcePoint:    sourcePoint,
				Title:          strings.TrimSpace(titleFlag),
				ModelSelection: modelSel,
				CreatedBy:      domain.ActorUser,
				CreationSource: domain.CreationSourceCLI,
			})
			if err != nil {
				return err
			}

			if st.asJSON {
				return st.writeJSON(cmd, map[string]any{
					"threadId":   res.TargetThreadID,
					"strategy":   res.Strategy,
					"transfer":   res.Transfer,
					"handoff":    res.Handoff,
					"projection": res.Projection,
				})
			}

			fmt.Fprintf(cmd.OutOrStdout(), "Forked thread %s -> %s (strategy=%s, provider=%s)\n",
				sourceID, res.TargetThreadID, res.Strategy, res.Projection.Thread.ProviderInstanceID)
			return nil
		},
	}

	cmd.Flags().StringVar(&runFlag, "run", "", "Fork from a specific run ID")
	cmd.Flags().StringVar(&checkpointFlag, "checkpoint", "", "Fork from a specific checkpoint ID")
	cmd.Flags().StringVar(&providerFlag, "provider", "", "Target provider instance ID for forked thread")
	cmd.Flags().StringVar(&modelFlag, "model", "", "Target model ID for forked thread")
	cmd.Flags().StringVar(&titleFlag, "title", "", "Optional title for the forked thread")
	return cmd
}

func newThreadSwitchProviderCmd(st *rootState) *cobra.Command {
	var (
		providerFlag string
		modelFlag    string
	)

	cmd := &cobra.Command{
		Use:   "switch-provider <thread-id>",
		Short: "Switch a thread's provider mid-conversation (native or portable context handoff)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(providerFlag) == "" {
				return fmt.Errorf("--provider is required")
			}
			ctx := cmd.Context()
			a, err := st.openApp(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = a.Close(context.Background()) }()

			tid := domain.ThreadID(args[0])
			modelSel, err := a.ResolveModelSelection(nil, domain.ProviderInstanceID(strings.TrimSpace(providerFlag)), modelFlag)
			if err != nil {
				return err
			}

			res, err := a.Engine().SwitchProvider(ctx, domain.ProviderSwitchCommand{
				BaseCommand: domain.BaseCommand{
					CommandID: domain.NewCommandID(),
					ThreadID:  tid,
					Type:      domain.CmdProviderSwitch,
				},
				ModelSelection: modelSel,
			})
			if err != nil {
				return err
			}

			if st.asJSON {
				return st.writeJSON(cmd, map[string]any{
					"threadId":       tid,
					"modelSelection": modelSel,
					"strategy":       res.Strategy,
					"transfer":       res.Transfer,
					"handoff":        res.Handoff,
					"receipt":        res.Receipt,
				})
			}

			fmt.Fprintf(cmd.OutOrStdout(), "Switched thread %s to provider %s (model=%s, strategy=%s)\n",
				tid, modelSel.InstanceID, modelSel.Model, res.Strategy)
			return nil
		},
	}

	cmd.Flags().StringVar(&providerFlag, "provider", "", "Target provider instance ID (required)")
	cmd.Flags().StringVar(&modelFlag, "model", "", "Optional target model ID")
	_ = cmd.MarkFlagRequired("provider")
	return cmd
}

func newThreadStopCmd(st *rootState) *cobra.Command {
	var reason string

	cmd := &cobra.Command{
		Use:   "stop <thread-id>",
		Short: "Interrupt an active turn or stop a thread",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			a, err := st.openController(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = a.Close(context.Background()) }()

			tid := domain.ThreadID(args[0])
			proj, ok, err := a.Engine().GetThreadProjection(ctx, tid)
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("%w: %s", orchestrator.ErrThreadNotFound, tid)
			}

			shell := domain.BuildThreadShell(proj)
			action := "stopped"
			var stop domain.Command = domain.ThreadStopCommand{
				BaseCommand: domain.BaseCommand{
					CommandID: domain.NewCommandID(),
					ThreadID:  tid,
					Type:      domain.CmdThreadStop,
				},
				Reason:             reason,
				StopDelegatedTasks: true,
			}
			if shell.ActiveRunID != nil {
				action = "interrupted"
				stop = domain.RunInterruptCommand{
					BaseCommand: domain.BaseCommand{
						CommandID: domain.NewCommandID(),
						ThreadID:  tid,
						Type:      domain.CmdRunInterrupt,
					},
					RunID:  *shell.ActiveRunID,
					Reason: reason,
				}
			}
			receipt, err := a.Submit(ctx, stop)
			if err != nil {
				return err
			}

			if st.asJSON {
				return st.writeJSON(cmd, map[string]any{
					"threadId": tid,
					"action":   action,
					"receipt":  receipt,
				})
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Thread %s %s\n", tid, action)
			return nil
		},
	}

	cmd.Flags().StringVar(&reason, "reason", "", "Optional stop/interrupt reason")
	return cmd
}

func newThreadApproveCmd(st *rootState) *cobra.Command {
	var (
		decisionFlag string
		optionFlag   string
		feedbackFlag string
	)

	cmd := &cobra.Command{
		Use:   "approve <thread-id> <request-id>",
		Short: "Respond to a pending approval request on a thread",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			a, err := st.openController(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = a.Close(context.Background()) }()

			tid := domain.ThreadID(args[0])
			reqID := domain.RuntimeRequestID(args[1])

			proj, ok, err := a.Engine().GetThreadProjection(ctx, tid)
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("%w: %s", orchestrator.ErrThreadNotFound, tid)
			}

			var targetReq *domain.RuntimeRequest
			for i := range proj.RuntimeRequests {
				if proj.RuntimeRequests[i].ID == reqID {
					cp := proj.RuntimeRequests[i]
					targetReq = &cp
					break
				}
			}

			raw := strings.TrimSpace(decisionFlag)
			if raw == "" {
				raw = strings.TrimSpace(optionFlag)
			}
			if raw == "" {
				raw = string(domain.ApprovalAccept)
			}

			decision, err := parseApprovalDecision(raw, targetReq)
			if err != nil {
				return err
			}

			receipt, err := a.Submit(ctx, domain.RuntimeRequestRespondCommand{
				BaseCommand: domain.BaseCommand{
					CommandID: domain.NewCommandID(),
					ThreadID:  tid,
					Type:      domain.CmdRuntimeRequestRespond,
				},
				RequestID: reqID,
				Decision:  &decision,
				Feedback:  feedbackFlag,
			})
			if err != nil {
				return err
			}

			if st.asJSON {
				return st.writeJSON(cmd, map[string]any{
					"threadId":  tid,
					"requestId": reqID,
					"decision":  decision,
					"feedback":  feedbackFlag,
					"receipt":   receipt,
				})
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Submitted decision %q for request %s on thread %s\n", decision, reqID, tid)
			return nil
		},
	}

	cmd.Flags().StringVar(&decisionFlag, "decision", "", "Approval decision (accept, acceptForSession, acceptAlways, decline, cancel)")
	cmd.Flags().StringVar(&optionFlag, "option", "", "Approval option index (1-based) or label")
	cmd.Flags().StringVar(&feedbackFlag, "feedback", "", "Optional feedback message")
	return cmd
}

func newThreadAnswerCmd(st *rootState) *cobra.Command {
	var (
		answersJSON string
		answerPairs []string
	)

	cmd := &cobra.Command{
		Use:   "answer <thread-id> <request-id>",
		Short: "Submit answers to a pending structured agent question",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			answers := make(domain.UserInputAnswers)
			if strings.TrimSpace(answersJSON) != "" {
				if err := json.Unmarshal([]byte(answersJSON), &answers); err != nil {
					return fmt.Errorf("parse --answers-json: %w", err)
				}
			}
			for _, kv := range answerPairs {
				k, v, ok := strings.Cut(kv, "=")
				if !ok || strings.TrimSpace(k) == "" {
					return fmt.Errorf("invalid --answer %q (expected key=value)", kv)
				}
				answers[strings.TrimSpace(k)] = v
			}
			if len(answers) == 0 {
				return fmt.Errorf("provide at least one --answer k=v or --answers-json")
			}

			ctx := cmd.Context()
			a, err := st.openController(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = a.Close(context.Background()) }()

			tid := domain.ThreadID(args[0])
			reqID := domain.RuntimeRequestID(args[1])

			receipt, err := a.Submit(ctx, domain.RuntimeRequestRespondCommand{
				BaseCommand: domain.BaseCommand{
					CommandID: domain.NewCommandID(),
					ThreadID:  tid,
					Type:      domain.CmdRuntimeRequestRespond,
				},
				RequestID: reqID,
				Answers:   answers,
			})
			if err != nil {
				return err
			}

			if st.asJSON {
				return st.writeJSON(cmd, map[string]any{
					"threadId":  tid,
					"requestId": reqID,
					"answers":   answers,
					"receipt":   receipt,
				})
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Submitted answers for request %s on thread %s\n", reqID, tid)
			return nil
		},
	}

	cmd.Flags().StringVar(&answersJSON, "answers-json", "", "JSON object mapping question IDs to answers")
	cmd.Flags().StringArrayVar(&answerPairs, "answer", nil, "Answer pair in key=value format (repeatable)")
	return cmd
}

func newThreadDeleteCmd(st *rootState) *cobra.Command {
	var force bool

	cmd := &cobra.Command{
		Use:     "delete <thread-id>",
		Aliases: []string{"rm"},
		Short:   "Delete a thread (and clean up its hidden checkpoint refs & worktree)",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			a, err := st.openApp(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = a.Close(context.Background()) }()

			tid := domain.ThreadID(args[0])
			if force {
				_, _ = a.Engine().StopThread(ctx, domain.ThreadStopCommand{
					BaseCommand: domain.BaseCommand{
						CommandID: domain.NewCommandID(),
						ThreadID:  tid,
						Type:      domain.CmdThreadStop,
					},
					Reason:             "deleted with --force",
					StopDelegatedTasks: true,
				})
			}

			receipt, err := a.Engine().DeleteThread(ctx, domain.ThreadDeleteCommand{
				BaseCommand: domain.BaseCommand{
					CommandID: domain.NewCommandID(),
					ThreadID:  tid,
					Type:      domain.CmdThreadDelete,
				},
			})
			if err != nil {
				return err
			}

			if st.asJSON {
				return st.writeJSON(cmd, map[string]any{
					"deleted":  true,
					"threadId": tid,
					"receipt":  receipt,
				})
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Deleted thread %s\n", tid)
			return nil
		},
	}

	cmd.Flags().BoolVar(&force, "force", false, "Force stop active runs before deleting")
	return cmd
}

func parseApprovalDecision(raw string, req *domain.RuntimeRequest) (domain.ApprovalDecision, error) {
	if req != nil && len(req.Options) > 0 {
		if idx, err := strconv.Atoi(raw); err == nil && idx >= 1 && idx <= len(req.Options) {
			return req.Options[idx-1].Decision, nil
		}
		for _, opt := range req.Options {
			if strings.EqualFold(opt.Label, raw) || strings.EqualFold(string(opt.Decision), raw) {
				return opt.Decision, nil
			}
		}
	}

	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "accept", "allow", "once", "yes", "y":
		return domain.ApprovalAccept, nil
	case "acceptforsession", "accept-for-session", "session":
		return domain.ApprovalAcceptForSession, nil
	case "acceptalways", "accept-always", "always":
		return domain.ApprovalAcceptAlways, nil
	case "decline", "deny", "no", "n", "reject":
		return domain.ApprovalDecline, nil
	case "cancel", "dismiss":
		return domain.ApprovalCancel, nil
	default:
		return "", fmt.Errorf("invalid approval decision %q (expected accept, acceptForSession, acceptAlways, decline, or cancel)", raw)
	}
}

func latestAssistantMessage(proj domain.ThreadProjection, runID *domain.RunID) string {
	for i := len(proj.Messages) - 1; i >= 0; i-- {
		m := proj.Messages[i]
		if m.Role != domain.MessageRoleAssistant {
			continue
		}
		if runID != nil && m.RunID != nil && *m.RunID != *runID {
			continue
		}
		if t := strings.TrimSpace(m.Text); t != "" {
			return t
		}
	}
	return ""
}
