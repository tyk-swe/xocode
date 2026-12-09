package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/app"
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
		newThreadRenameCmd(st),
		newThreadMoveCmd(st),
		newThreadAutoSettleCmd(st),
		newThreadArchiveCmd(st),
		newThreadUnarchiveCmd(st),
		newThreadSettleCmd(st),
		newThreadModeCmd(st),
		newThreadForkCmd(st),
		newThreadMergeBackCmd(st),
		newThreadSwitchProviderCmd(st),
		newThreadStopCmd(st),
		newThreadRetryCmd(st),
		newThreadQueueCmd(st),
		newThreadApproveCmd(st),
		newThreadAnswerCmd(st),
		newThreadDeleteCmd(st),
	)
	return cmd
}

func readPromptInput(cmd *cobra.Command, args []string, fileFlag string) (string, bool, error) {
	file := strings.TrimSpace(fileFlag)
	if file != "" {
		if len(args) > 0 {
			return "", false, fmt.Errorf("cannot combine --file with positional prompt arguments")
		}
		if file == "-" {
			data, err := io.ReadAll(cmd.InOrStdin())
			if err != nil {
				return "", false, fmt.Errorf("read prompt from stdin: %w", err)
			}
			return strings.TrimSpace(string(data)), true, nil
		}
		data, err := os.ReadFile(file)
		if err != nil {
			return "", false, fmt.Errorf("read prompt file %q: %w", file, err)
		}
		return strings.TrimSpace(string(data)), true, nil
	}
	if len(args) == 1 && args[0] == "-" {
		data, err := io.ReadAll(cmd.InOrStdin())
		if err != nil {
			return "", false, fmt.Errorf("read prompt from stdin: %w", err)
		}
		return strings.TrimSpace(string(data)), true, nil
	}
	return strings.TrimSpace(strings.Join(args, " ")), len(args) > 0, nil
}

func validateWaitOutputFlags(asJSON, waitFlag, outputOnly bool) error {
	if outputOnly && asJSON {
		return fmt.Errorf("--output-only cannot be used with --json")
	}
	if outputOnly && !waitFlag {
		return fmt.Errorf("--output-only cannot be used with --wait=false")
	}
	return nil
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
		fileFlag        string
		waitFlag        bool
		outputOnlyFlag  bool
		quietFlag       bool
		attachFlags     []string
	)

	cmd := &cobra.Command{
		Use:   "start [prompt|-]",
		Short: "Start a new coding-agent thread (optionally with an initial prompt)",
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateWaitOutputFlags(st.asJSON, waitFlag, outputOnlyFlag); err != nil {
				return err
			}
			effort, err := domain.NormalizeEffort(effortFlag)
			if err != nil {
				return err
			}

			branch := strings.TrimSpace(branchFlag)
			baseBranch := strings.TrimSpace(baseBranchFlag)
			worktreeChanged := cmd.Flags().Changed("worktree")
			if worktreeChanged && !useWorktree && (branch != "" || baseBranch != "") {
				return fmt.Errorf("--branch and --base cannot be used with --worktree=false")
			}

			prompt, fromInput, err := readPromptInput(cmd, args, fileFlag)
			if err != nil {
				return err
			}
			if fromInput && prompt == "" && len(attachFlags) == 0 {
				return fmt.Errorf("prompt must not be empty without attachments")
			}
			if !waitFlag && (prompt != "" || len(attachFlags) > 0) {
				return fmt.Errorf("--wait=false cannot run an initial prompt because xocode has no background daemon (omit the prompt to create an idle thread without waiting)")
			}

			return st.withWriter(cmd, func(ctx context.Context, a *app.App) error {
				project, err := resolveProjectForFlag(ctx, a, projectFlag, true)
				if err != nil {
					return err
				}

				createWorktree := useWorktree
				if !worktreeChanged {
					createWorktree = a.Config().Defaults.UseWorktree || project.DefaultUseWorktree || branch != "" || baseBranch != ""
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
				runtimeMode = cmp.Or(runtimeMode, a.Config().Defaults.RuntimeMode)

				interactionMode := domain.InteractionMode(strings.TrimSpace(interactionFlag))
				if interactionMode != "" && !domain.ValidInteractionMode(interactionMode) {
					return fmt.Errorf("invalid interaction mode %q", interactionMode)
				}
				interactionMode = cmp.Or(interactionMode, a.Config().Defaults.InteractionMode)

				var initMsg *domain.InitialMessageInput
				if prompt != "" || len(attachFlags) > 0 {
					initMsg = &domain.InitialMessageInput{
						MessageID: domain.NewMessageID(),
						Text:      prompt,
					}
				}

				title := strings.TrimSpace(titleFlag)
				if title == "" && prompt != "" {
					title = truncateText(prompt, 60)
				}
				if title == "" && len(attachFlags) > 0 {
					title = truncateText(filepath.Base(attachFlags[0]), 60)
				}

				commandID := domain.NewCommandID()
				proj, err := app.Attaching(ctx, a, commandID, attachFlags, func(attachments []domain.ChatAttachment) (domain.ThreadProjection, error) {
					if initMsg != nil {
						initMsg.Attachments = attachments
					}
					return a.Engine().CreateThread(ctx, orchestrator.CreateThreadInput{
						CommandID:       commandID,
						ProjectID:       project.ID,
						Title:           title,
						GenerateTitle:   strings.TrimSpace(titleFlag) == "",
						ModelSelection:  modelSel,
						RuntimeMode:     runtimeMode,
						InteractionMode: interactionMode,
						CreateWorktree:  createWorktree,
						Branch:          branch,
						BaseBranch:      baseBranch,
						RunSetupScripts: true,
						CreatedBy:       domain.ActorUser,
						CreationSource:  domain.CreationSourceCLI,
						InitialMessage:  initMsg,
					})
				})
				if err != nil {
					return err
				}

				if !st.asJSON && !quietFlag && !outputOnlyFlag {
					printThreadCreated(cmd.OutOrStdout(), proj)
				}
				if initMsg == nil {
					stopWatching := st.watchActivity(ctx, a, cmd.ErrOrStderr(), threadAndSubagents(proj.Thread.ID), proj.Thread.ID, snapshotSeenItems(proj), !st.asJSON && !quietFlag && !outputOnlyFlag)
					drainErr := a.Drain(ctx)
					stopWatching()
					if drainErr != nil {
						return drainErr
					}
					prepared, err := loadProjection(ctx, a, proj.Thread.ID)
					if err != nil {
						return err
					}
					failure := failedSetupScript(proj, prepared)
					if st.asJSON {
						return errors.Join(st.writeJSON(cmd, map[string]any{"thread": prepared.Thread, "projection": prepared}), failure)
					}
					return failure
				}

				return st.finishAwaitedMessage(cmd, a, proj.Thread.ID, initMsg.MessageID, waitOutputOptions{
					quiet:      quietFlag,
					outputOnly: outputOnlyFlag,
				}, func(run domain.Run, finalProj domain.ThreadProjection) map[string]any {
					return map[string]any{
						"thread":     finalProj.Thread,
						"projection": finalProj,
						"run":        run,
					}
				})
			})
		},
	}

	cmd.Flags().StringVar(&projectFlag, "project", "", "Project ID, workspace path, or title (default: current directory)")
	cmd.Flags().StringVar(&providerFlag, "provider", "", "Provider instance ID (e.g. claude, codex, or custom ACP ID)")
	cmd.Flags().StringVar(&modelFlag, "model", "", "Model ID to use for the thread")
	cmd.Flags().StringVar(&effortFlag, "effort", "", "Reasoning effort level (none, minimal, low, medium, high, xhigh, max, ultra, ultrathink)")
	cmd.Flags().BoolVar(&fastFlag, "fast", false, "Enable fast mode / priority service tier when supported")
	cmd.Flags().StringVar(&modeFlag, "mode", "", "Runtime permission mode (approval-required, auto-accept-edits, auto, full-access)")
	cmd.Flags().StringVar(&interactionFlag, "interaction", "", "Interaction mode (default, plan)")
	cmd.Flags().BoolVar(&useWorktree, "worktree", false, "Isolate thread in a dedicated Git worktree")
	cmd.Flags().StringVar(&branchFlag, "branch", "", "Branch name when creating a worktree")
	cmd.Flags().StringVar(&baseBranchFlag, "base", "", "Base Git ref when creating a worktree")
	cmd.Flags().StringVar(&titleFlag, "title", "", "Optional thread title")
	cmd.Flags().StringVarP(&fileFlag, "file", "f", "", "Read initial prompt from file (use - for stdin)")
	cmd.Flags().BoolVar(&waitFlag, "wait", true, "Wait for the initial turn to finish (pass --wait=false to return immediately)")
	cmd.Flags().BoolVar(&outputOnlyFlag, "output-only", false, "Print only the final assistant reply to stdout")
	cmd.Flags().BoolVarP(&quietFlag, "quiet", "q", false, "Suppress progress updates and status banners")
	cmd.Flags().StringArrayVar(&attachFlags, "attach", nil, "Attach an image or file to the initial prompt (repeatable)")
	return cmd
}

func failedSetupScript(created, prepared domain.ThreadProjection) error {
	for _, item := range prepared.TurnItems {
		if item.Type != domain.TurnItemCommandExecution || item.Status != domain.TurnItemStatusFailed ||
			slices.ContainsFunc(created.TurnItems, func(known domain.TurnItem) bool { return known.ID == item.ID }) {
			continue
		}
		return fmt.Errorf("setup script %q failed in %s", cmp.Or(item.Title, item.Command), prepared.Thread.WorktreePath)
	}
	return nil
}

func printThreadCreated(out io.Writer, proj domain.ThreadProjection) {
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
	if len(proj.Runs) == 0 {
		return
	}
	run := proj.Runs[len(proj.Runs)-1]
	if run.WorkspacePreparation != nil {
		fmt.Fprintf(out, "Run %s is preparing its worktree before the first turn\n", run.ID)
		return
	}
	fmt.Fprintf(out, "Run %s started\n", run.ID)
}

func applySendModelOverride(
	ctx context.Context,
	a *app.App,
	threadID domain.ThreadID,
	modelFlag string,
	effort string,
	fastChanged bool,
	fastFlag bool,
) (*domain.ModelSelection, error) {
	trimmedModel := strings.TrimSpace(modelFlag)
	if trimmedModel == "" && effort == "" && !fastChanged {
		return nil, nil
	}
	existingProj, err := loadProjection(ctx, a, threadID)
	if err != nil {
		return nil, err
	}
	updatedSel := cloneModelSelection(existingProj.Thread.ModelSelection)
	updatedSel.InstanceID = cmp.Or(updatedSel.InstanceID, existingProj.Thread.ProviderInstanceID)
	if trimmedModel != "" {
		updatedSel.Model = trimmedModel
	}
	updatedSel = applyModelOptionFlags(updatedSel, effort, fastChanged, fastFlag)
	if _, err := a.Submit(ctx, domain.ThreadModelSelectionSetCommand{
		BaseCommand:    domain.NewBaseCommand(threadID, domain.CmdThreadModelSelectionSet),
		ModelSelection: updatedSel,
	}); err != nil {
		return nil, err
	}
	return &updatedSel, nil
}

func newThreadSendCmd(st *rootState) *cobra.Command {
	var (
		modelFlag      string
		effortFlag     string
		fastFlag       bool
		steerFlag      bool
		queueFlag      bool
		fileFlag       string
		waitFlag       bool
		outputOnlyFlag bool
		quietFlag      bool
		attachFlags    []string
	)

	cmd := &cobra.Command{
		Use:   "send <thread-id> [message|-]",
		Short: "Send a message to an existing thread",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateWaitOutputFlags(st.asJSON, waitFlag, outputOnlyFlag); err != nil {
				return err
			}
			effort, err := domain.NormalizeEffort(effortFlag)
			if err != nil {
				return err
			}

			text, _, err := readPromptInput(cmd, args[1:], fileFlag)
			if err != nil {
				return err
			}
			if text == "" && len(attachFlags) == 0 {
				return fmt.Errorf("message must not be empty without attachments")
			}

			open := func(ctx context.Context) (*app.App, error) {
				return st.openSender(ctx, steerFlag || queueFlag)
			}
			return st.withApp(cmd, open, func(ctx context.Context, a *app.App) error {
				if !waitFlag && !a.IsReader() {
					return fmt.Errorf("--wait=false requires another running xocode session (use --queue or --steer while xocode is running)")
				}
				existingProj, err := resolveThreadProjection(ctx, a, args[0])
				if err != nil {
					return err
				}
				threadID := existingProj.Thread.ID
				initialSeen := snapshotSeenItems(existingProj)

				modelSelOverride, err := applySendModelOverride(ctx, a, threadID, modelFlag, effort, cmd.Flags().Changed("fast"), fastFlag)
				if err != nil {
					return err
				}

				modeType := domain.DispatchStartImmediately
				if steerFlag {
					modeType = domain.DispatchSteerActive
				} else if queueFlag {
					modeType = domain.DispatchQueueAfterActive
				}
				delivery := domain.DeliveryFor(modeType)

				base := domain.NewBaseCommand(threadID, domain.CmdMessageDispatch)
				res, err := app.Attaching(ctx, a, base.CommandID, attachFlags, func(attachments []domain.ChatAttachment) (orchestrator.SendMessageResult, error) {
					return a.SendMessage(ctx, domain.MessageDispatchCommand{
						BaseCommand:    base,
						MessageID:      domain.NewMessageID(),
						Text:           text,
						Attachments:    attachments,
						ModelSelection: modelSelOverride,
						DispatchMode:   delivery.DispatchMode,
						DeliveryIntent: delivery.DeliveryIntent,
						ExplicitQueue:  delivery.ExplicitQueue,
						CreatedBy:      domain.ActorUser,
						CreationSource: domain.CreationSourceCLI,
					})
				})
				if err != nil {
					return err
				}

				if !st.asJSON && !quietFlag && !outputOnlyFlag {
					runLabel := ""
					if res.RunID != nil {
						runLabel = fmt.Sprintf(", run=%s", *res.RunID)
					}
					fmt.Fprintf(cmd.OutOrStdout(), "Sent message %s to thread %s (mode=%s%s)\n",
						res.MessageID, threadID, res.DispatchMode.Type, runLabel)
				}
				if !waitFlag {
					if st.asJSON {
						payload := map[string]any{
							"threadId":     threadID,
							"messageId":    res.MessageID,
							"dispatchMode": res.DispatchMode,
							"receipt":      res.Receipt,
						}
						if res.RunID != nil {
							payload["runId"] = *res.RunID
						}
						if modelSelOverride != nil {
							payload["modelSelection"] = modelSelOverride
						}
						return st.writeJSON(cmd, payload)
					}
					return nil
				}

				return st.finishAwaitedMessage(cmd, a, threadID, res.MessageID, waitOutputOptions{
					quiet:       quietFlag,
					outputOnly:  outputOnlyFlag,
					initialSeen: initialSeen,
				}, func(run domain.Run, proj domain.ThreadProjection) map[string]any {
					payload := map[string]any{
						"threadId":     threadID,
						"messageId":    res.MessageID,
						"dispatchMode": res.DispatchMode,
						"runId":        run.ID,
						"receipt":      res.Receipt,
						"run":          run,
						"projection":   proj,
					}
					if modelSelOverride != nil {
						payload["modelSelection"] = modelSelOverride
					}
					return payload
				})
			})
		},
	}

	cmd.Flags().StringVar(&modelFlag, "model", "", "Switch model ID before dispatching this turn")
	cmd.Flags().StringVar(&effortFlag, "effort", "", "Reasoning effort level (none, minimal, low, medium, high, xhigh, max, ultra, ultrathink)")
	cmd.Flags().BoolVar(&fastFlag, "fast", false, "Enable fast mode / priority service tier when supported")
	cmd.Flags().BoolVar(&steerFlag, "steer", false, "Steer the running turn instead of queuing, restarting it when the provider cannot steer live")
	cmd.Flags().BoolVar(&queueFlag, "queue", false, "Explicitly queue message after active run")
	cmd.Flags().StringVarP(&fileFlag, "file", "f", "", "Read message text from file (use - for stdin)")
	cmd.Flags().BoolVar(&waitFlag, "wait", true, "Wait for the resulting run to finish (pass --wait=false to return immediately)")
	cmd.Flags().BoolVar(&outputOnlyFlag, "output-only", false, "Print only the final assistant reply to stdout")
	cmd.Flags().BoolVarP(&quietFlag, "quiet", "q", false, "Suppress progress updates and status banners")
	cmd.Flags().StringArrayVar(&attachFlags, "attach", nil, "Attach an image or file to the message (repeatable)")
	cmd.MarkFlagsMutuallyExclusive("steer", "queue")
	return cmd
}

func cloneModelSelection(sel domain.ModelSelection) domain.ModelSelection {
	if len(sel.Options) > 0 {
		sel.Options = maps.Clone(sel.Options)
	}
	return sel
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

func formatRelativeTime(now, at time.Time) string {
	if at.IsZero() {
		return "-"
	}
	age := now.Sub(at)
	if age < 0 {
		age = 0
	}
	switch {
	case age < time.Minute:
		return "just now"
	case age < time.Hour:
		return fmt.Sprintf("%dm ago", int(age.Minutes()))
	case age < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(age.Hours()))
	case age < 30*24*time.Hour:
		return fmt.Sprintf("%dd ago", int(age.Hours()/24))
	default:
		return at.Local().Format("2006-01-02")
	}
}

func formatThreadListBranch(s domain.ThreadShell) string {
	branch := strings.TrimSpace(s.Branch)
	if s.WorktreePath != "" {
		if branch == "" {
			return "worktree"
		}
		return branch + " (wt)"
	}
	return valueOrDash(branch)
}

func formatThreadListStatus(s domain.ThreadShell) string {
	status := string(s.Status)
	if s.PendingRuntimeRequest != nil {
		kind := "approval"
		if s.PendingRuntimeRequest.Kind == domain.RequestKindUserInput {
			kind = "input"
		}
		status += fmt.Sprintf(" (pending %s)", kind)
	}
	if s.Settled {
		status += " (settled)"
	}
	if s.ArchivedAt != nil {
		status += " (archived)"
	}
	return status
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
			return st.withReader(cmd, func(ctx context.Context, a *app.App) error {
				projectID, err := resolveOptionalProjectID(ctx, a, projectFlag)
				if err != nil {
					return err
				}
				shells, err := a.Engine().ListThreadShells(ctx, store.ThreadListFilter{
					ProjectID:       projectID,
					IncludeArchived: includeAll,
				})
				if err != nil {
					return err
				}
				projectNames := make(map[domain.ProjectID]string)
				if !st.asJSON {
					if projects, perr := a.Engine().ListProjects(ctx); perr == nil {
						for _, p := range projects {
							projectNames[p.ID] = cmp.Or(strings.TrimSpace(p.Title), string(p.ID))
						}
					}
				}
				now := time.Now()
				return writeList(st, cmd, domain.SortThreadShells(shells), "No threads found.",
					"ID\tPROJECT\tSTATUS\tBRANCH\tPROVIDER\tMODEL\tCHECKPOINTS\tUPDATED\tTITLE",
					func(w io.Writer, s domain.ThreadShell) {
						projName := cmp.Or(projectNames[s.ProjectID], string(s.ProjectID))
						fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\n",
							s.ID,
							truncateText(projName, 24),
							formatThreadListStatus(s),
							truncateText(formatThreadListBranch(s), 28),
							s.ProviderInstanceID,
							valueOrDash(s.ModelSelection.Model),
							s.CheckpointCount,
							formatRelativeTime(now, s.UpdatedAt),
							truncateText(s.Title, 50))
					})
			})
		},
	}

	cmd.Flags().StringVar(&projectFlag, "project", "", "Filter by project ID, path, or title")
	cmd.Flags().BoolVar(&includeAll, "all", false, "Include archived threads")
	return cmd
}

func threadShowContextUsage(proj domain.ThreadProjection) (*domain.TokenUsage, *float64) {
	var totalCost *float64
	for _, pt := range proj.ProviderThreads {
		if pt.ContextUsage == nil || pt.ContextUsage.TotalCostUSD == nil {
			continue
		}
		sum := *pt.ContextUsage.TotalCostUSD
		if totalCost != nil {
			sum += *totalCost
		}
		totalCost = &sum
	}
	if id := proj.Thread.ActiveProviderThreadID; id != nil {
		for _, pt := range proj.ProviderThreads {
			if pt.ID == *id && pt.ContextUsage != nil {
				return pt.ContextUsage, totalCost
			}
		}
	}
	for i := len(proj.ProviderThreads) - 1; i >= 0; i-- {
		if proj.ProviderThreads[i].ContextUsage != nil {
			return proj.ProviderThreads[i].ContextUsage, totalCost
		}
	}
	return nil, totalCost
}

func runErrorFailure(proj domain.ThreadProjection, run domain.Run) (string, string) {
	for i := len(proj.TurnItems) - 1; i >= 0; i-- {
		it := proj.TurnItems[i]
		if it.Type != domain.TurnItemError || it.RunID == nil || *it.RunID != run.ID {
			continue
		}
		if it.Failure != nil {
			return string(it.Failure.Class), cmp.Or(it.Failure.Message, it.Text)
		}
		if strings.TrimSpace(it.Text) != "" {
			return "", it.Text
		}
	}
	return "", app.RunFailureDetail(proj, run)
}

func summarizeToolItem(it domain.TurnItem) (string, bool) {
	switch it.Type {
	case domain.TurnItemCommandExecution:
		detail := fmt.Sprintf("command %q", truncateText(cmp.Or(it.Command, it.Title), 70))
		if it.ExitCode != nil {
			detail += fmt.Sprintf(" (exit=%d)", *it.ExitCode)
		}
		return detail, true
	case domain.TurnItemFileRead:
		return fmt.Sprintf("read %s", truncateText(cmp.Or(it.FileName, it.Command, it.Title), 70)), true
	case domain.TurnItemFileChange:
		paths := make([]string, 0, len(it.FileChanges))
		for _, fc := range it.FileChanges {
			if fc.Path != "" {
				paths = append(paths, fc.Path)
			}
		}
		target := cmp.Or(strings.Join(paths, ", "), it.FileName, it.Title, "files")
		return fmt.Sprintf("edit %s", truncateText(target, 70)), true
	case domain.TurnItemFileSearch:
		return fmt.Sprintf("search %q", truncateText(cmp.Or(it.Pattern, it.Command, it.Title), 70)), true
	case domain.TurnItemWebSearch:
		return fmt.Sprintf("web %q", truncateText(cmp.Or(it.Pattern, it.Command, it.Title), 70)), true
	case domain.TurnItemDynamicTool:
		return fmt.Sprintf("tool %s", truncateText(cmp.Or(it.ToolName, it.Title), 70)), true
	default:
		return "", false
	}
}

func newThreadShowCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:   "show <thread-id>",
		Short: "Show full thread state, runs, tools, plans, usage, messages, checkpoints, and pending requests",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.withReader(cmd, func(ctx context.Context, a *app.App) error {
				proj, err := resolveThreadProjection(ctx, a, args[0])
				if err != nil {
					return err
				}
				if st.asJSON {
					return st.writeJSON(cmd, proj)
				}

				out := cmd.OutOrStdout()
				shell := domain.BuildThreadShell(proj)
				fmt.Fprintf(out, "Thread:      %s\n", proj.Thread.ID)
				fmt.Fprintf(out, "Title:       %s\n", proj.Thread.Title)
				fmt.Fprintf(out, "Project:     %s\n", proj.Thread.ProjectID)
				fmt.Fprintf(out, "Status:      %s\n", formatThreadListStatus(shell))
				fmt.Fprintf(out, "Provider:    %s (%s)\n", proj.Thread.ProviderInstanceID, proj.Thread.ModelSelection.Model)
				fmt.Fprintf(out, "Modes:       runtime=%s, interaction=%s\n", proj.Thread.RuntimeMode, proj.Thread.InteractionMode)
				if proj.Thread.WorktreePath != "" {
					fmt.Fprintf(out, "Worktree:    %s (branch=%s)\n", proj.Thread.WorktreePath, proj.Thread.Branch)
				} else if proj.Thread.Branch != "" {
					fmt.Fprintf(out, "Branch:      %s\n", proj.Thread.Branch)
				}
				if proj.Thread.ForkedFrom != nil {
					fmt.Fprintf(out, "Forked From: %s (%s)\n", proj.Thread.ForkedFrom.ThreadID, proj.Thread.ForkedFrom.Type)
				}

				if usage, totalCost := threadShowContextUsage(proj); usage != nil || totalCost != nil {
					var parts []string
					if usage != nil {
						if usage.UsedTokens > 0 {
							toks := fmt.Sprintf("used=%d", usage.UsedTokens)
							if usage.MaxTokens != nil && *usage.MaxTokens > 0 {
								toks += fmt.Sprintf("/%d", *usage.MaxTokens)
							}
							parts = append(parts, toks)
						}
						if usage.InputTokens > 0 {
							parts = append(parts, fmt.Sprintf("in=%d", usage.InputTokens))
						}
						if usage.CachedInputTokens > 0 {
							parts = append(parts, fmt.Sprintf("cached=%d", usage.CachedInputTokens))
						}
						if usage.OutputTokens > 0 {
							parts = append(parts, fmt.Sprintf("out=%d", usage.OutputTokens))
						}
						if usage.ReasoningOutputTokens > 0 {
							parts = append(parts, fmt.Sprintf("reasoning=%d", usage.ReasoningOutputTokens))
						}
					}
					if totalCost != nil {
						parts = append(parts, fmt.Sprintf("cost=$%.4f", *totalCost))
					}
					if len(parts) > 0 {
						fmt.Fprintf(out, "Usage:       %s\n", strings.Join(parts, ", "))
					}
				}

				if len(proj.Runs) > 0 {
					fmt.Fprintf(out, "\nRuns (%d):\n", len(proj.Runs))
					for _, r := range proj.Runs {
						cp := ""
						if r.CheckpointID != nil {
							cp = fmt.Sprintf(" checkpoint=%s", *r.CheckpointID)
						}
						fmt.Fprintf(out, "  #%d %s [%s]%s\n", r.Ordinal, r.ID, r.Status, cp)
						if class, detail := runErrorFailure(proj, r); detail != "" {
							if class != "" {
								fmt.Fprintf(out, "    failure [%s]: %s\n", class, detail)
							} else {
								fmt.Fprintf(out, "    failure: %s\n", detail)
							}
						}
					}
				}

				var toolLines []string
				for _, it := range proj.TurnItems {
					if summary, ok := summarizeToolItem(it); ok {
						line := fmt.Sprintf("  [%s] %s", it.Status, summary)
						if it.Failure != nil && it.Failure.Message != "" {
							line += fmt.Sprintf(" (error: %s)", truncateText(it.Failure.Message, 80))
						}
						toolLines = append(toolLines, line)
					}
				}
				if len(toolLines) > 0 {
					fmt.Fprintf(out, "\nTools (%d):\n", len(toolLines))
					for _, line := range toolLines {
						fmt.Fprintln(out, line)
					}
				}

				if len(proj.Plans) > 0 {
					fmt.Fprintf(out, "\nPlans (%d):\n", len(proj.Plans))
					for _, plan := range proj.Plans {
						fmt.Fprintf(out, "  %s [%s/%s]", plan.ID, plan.Kind, plan.Status)
						if plan.Explanation != "" {
							fmt.Fprintf(out, " %s", truncateText(plan.Explanation, 80))
						}
						fmt.Fprintln(out)
						for _, step := range plan.Steps {
							fmt.Fprintf(out, "    - [%s] %s\n", cmp.Or(step.Status, "pending"), truncateText(step.Text, 80))
						}
						if len(plan.Steps) == 0 && strings.TrimSpace(plan.Markdown) != "" {
							fmt.Fprintf(out, "    %s\n", truncateText(plan.Markdown, 100))
						}
					}
				}

				if len(proj.Subagents) > 0 {
					fmt.Fprintf(out, "\nSubagents (%d):\n", len(proj.Subagents))
					for _, sub := range proj.Subagents {
						fmt.Fprintf(out, "  %s [%s] title=%q prompt=%q\n", sub.ID, sub.Status, truncateText(sub.Title, 80), truncateText(sub.Prompt, 80))
						if sub.ChildThreadID != nil {
							fmt.Fprintf(out, "    thread=%s\n", *sub.ChildThreadID)
						}
						if sub.CompletionWake != "" {
							fmt.Fprintf(out, "    wake=%s\n", sub.CompletionWake)
						}
						if sub.DeliveryState != "" {
							fmt.Fprintf(out, "    completion=%s\n", sub.DeliveryState)
						}
						if sub.ObservedByRunID != nil {
							fmt.Fprintf(out, "    read_by=%s\n", *sub.ObservedByRunID)
						}
						if sub.Result != "" {
							fmt.Fprintf(out, "    result=%q\n", truncateText(sub.Result, 80))
						}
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
						fmt.Fprintf(out, "  #%d %s [%s] %s (%s)\n", cp.OrdinalWithinScope, cp.ID, cp.Status, shortSHA(cp.CommitSHA), cp.Ref)
					}
				}

				if len(proj.Messages) > 0 {
					fmt.Fprintf(out, "\nMessages (%d):\n", len(proj.Messages))
					for _, m := range proj.Messages {
						fmt.Fprintf(out, "  [%s] %s\n", m.Role, m.Text)
						for _, attachment := range m.Attachments {
							fmt.Fprintf(out, "    attached %s %q at %s\n", attachment.Kind, attachment.Name, attachment.Path)
						}
					}
				}
				return nil
			})
		},
	}
}

func newThreadRenameCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:   "rename <thread-id> <title>",
		Short: "Rename a thread",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			title := strings.TrimSpace(strings.Join(args[1:], " "))
			if title == "" {
				return fmt.Errorf("title must not be empty")
			}
			return st.withWriter(cmd, func(ctx context.Context, a *app.App) error {
				tid, err := resolveThreadID(ctx, a, args[0])
				if err != nil {
					return err
				}
				if _, err := a.Submit(ctx, domain.ThreadMetadataUpdateCommand{
					BaseCommand: domain.NewBaseCommand(tid, domain.CmdThreadMetadataUpdate),
					Title:       &title,
				}); err != nil {
					return err
				}
				if err := a.Drain(ctx); err != nil {
					return err
				}
				proj, err := loadProjection(ctx, a, tid)
				if err != nil {
					return err
				}
				return st.writeResult(cmd, map[string]any{
					"threadId":   tid,
					"title":      proj.Thread.Title,
					"thread":     proj.Thread,
					"projection": proj,
				}, "Renamed thread %s to %q\n", tid, proj.Thread.Title)
			})
		},
	}
}

func newThreadMoveCmd(st *rootState) *cobra.Command {
	var (
		projectFlag   string
		directoryFlag string
	)

	cmd := &cobra.Command{
		Use:   "move <thread-id>",
		Short: "Move a thread to another project and, optionally, another directory",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(projectFlag) == "" {
				return fmt.Errorf("--project is required")
			}
			return st.withController(cmd, func(ctx context.Context, a *app.App) error {
				current, err := resolveThreadProjection(ctx, a, args[0])
				if err != nil {
					return err
				}
				target, err := a.ResolveProject(ctx, projectFlag)
				if err != nil {
					return err
				}
				worktreePath := ""
				if raw := strings.TrimSpace(directoryFlag); raw != "" {
					abs, err := filepath.Abs(raw)
					if err != nil {
						return fmt.Errorf("resolve destination directory: %w", err)
					}
					worktreePath = abs
				}
				threadID := current.Thread.ID
				receipt, err := a.Submit(ctx, domain.ThreadWorkspaceMoveCommand{
					BaseCommand:          domain.NewBaseCommand(threadID, domain.CmdThreadWorkspaceMove),
					ProjectID:            target.ID,
					WorktreePath:         worktreePath,
					ExpectedProjectID:    current.Thread.ProjectID,
					ExpectedWorktreePath: current.Thread.WorktreePath,
				})
				if err = errors.Join(err, a.Drain(ctx)); err != nil {
					return err
				}
				updated, err := loadProjection(ctx, a, threadID)
				if err != nil {
					return err
				}
				destination := cmp.Or(updated.Thread.WorktreePath, target.WorkspaceRoot)
				return st.writeResult(cmd, map[string]any{
					"threadId":   threadID,
					"project":    target,
					"thread":     updated.Thread,
					"projection": updated,
					"receipt":    receipt,
				}, "Moved thread %s to project %s (%s)\n", threadID, target.Title, destination)
			})
		},
	}

	cmd.Flags().StringVar(&projectFlag, "project", "", "Destination project ID, workspace path, or title")
	cmd.Flags().StringVar(&directoryFlag, "directory", "", "Existing directory for the thread (default: project root)")
	return cmd
}

func newThreadAutoSettleCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:   "auto-settle <thread-id> <never|default>",
		Short: "Set whether a thread is exempt from automatic settlement",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			var disabled bool
			switch strings.ToLower(strings.TrimSpace(args[1])) {
			case "never":
				disabled = true
			case "default":
				disabled = false
			default:
				return fmt.Errorf("expected never or default, got %q", args[1])
			}
			return st.withController(cmd, func(ctx context.Context, a *app.App) error {
				tid, err := resolveThreadID(ctx, a, args[0])
				if err != nil {
					return err
				}
				command := domain.ThreadAutoSettleSetCommand{
					BaseCommand: domain.NewBaseCommand(tid, domain.CmdThreadAutoSettleSet),
					Disabled:    disabled,
				}
				if _, err := a.Submit(ctx, command); err != nil {
					return err
				}
				proj, err := loadProjection(ctx, a, tid)
				if err != nil {
					return err
				}
				behavior := "default"
				if disabled {
					behavior = "never"
				}
				return st.writeResult(cmd, map[string]any{
					"threadId":  tid,
					"behavior":  behavior,
					"thread":    proj.Thread,
					"updatedAt": proj.Thread.UpdatedAt,
				}, "Thread %s auto-settle behavior: %s\n", tid, behavior)
			})
		},
	}
}

func newThreadArchiveCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:   "archive <thread-id>",
		Short: "Archive a thread",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.withWriter(cmd, func(ctx context.Context, a *app.App) error {
				tid, err := resolveThreadID(ctx, a, args[0])
				if err != nil {
					return err
				}
				receipt, err := a.Engine().Dispatch(ctx, domain.ThreadArchiveCommand{
					BaseCommand: domain.NewBaseCommand(tid, domain.CmdThreadArchive),
				})
				if err = errors.Join(err, a.Drain(ctx)); err != nil {
					return err
				}
				return st.writeResult(cmd, map[string]any{
					"archived": true,
					"threadId": tid,
					"receipt":  receipt,
				}, "Archived thread %s\n", tid)
			})
		},
	}
}

func newThreadSettleCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:   "settle <thread-id>",
		Short: "Settle a thread and run its project's settle scripts",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.withWriter(cmd, func(ctx context.Context, a *app.App) error {
				tid, err := resolveThreadID(ctx, a, args[0])
				if err != nil {
					return err
				}
				receipt, err := a.Engine().Dispatch(ctx, domain.ThreadSettleSetCommand{
					BaseCommand: domain.NewBaseCommand(tid, domain.CmdThreadSettleSet),
					Settled:     true,
				})
				if err = errors.Join(err, a.Drain(ctx)); err != nil {
					return err
				}
				return st.writeResult(cmd, map[string]any{
					"settled":  true,
					"threadId": tid,
					"receipt":  receipt,
				}, "Settled thread %s\n", tid)
			})
		},
	}
}

func newThreadUnarchiveCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:   "unarchive <thread-id>",
		Short: "Unarchive a thread",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.withWriter(cmd, func(ctx context.Context, a *app.App) error {
				tid, err := resolveThreadID(ctx, a, args[0])
				if err != nil {
					return err
				}
				receipt, err := a.Engine().Dispatch(ctx, domain.ThreadUnarchiveCommand{
					BaseCommand: domain.NewBaseCommand(tid, domain.CmdThreadUnarchive),
				})
				if err = errors.Join(err, a.Drain(ctx)); err != nil {
					return err
				}
				return st.writeResult(cmd, map[string]any{
					"archived": false,
					"threadId": tid,
					"receipt":  receipt,
				}, "Unarchived thread %s\n", tid)
			})
		},
	}
}

func newThreadModeCmd(st *rootState) *cobra.Command {
	var (
		runtimeFlag     string
		interactionFlag string
	)

	cmd := &cobra.Command{
		Use:   "mode <thread-id>",
		Short: "Update a thread's runtime permission mode and/or interaction mode",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			runtimeMode := domain.RuntimeMode(strings.TrimSpace(runtimeFlag))
			interactionMode := domain.InteractionMode(strings.TrimSpace(interactionFlag))
			if runtimeMode == "" && interactionMode == "" {
				return fmt.Errorf("provide --mode and/or --interaction")
			}
			if runtimeMode != "" && !domain.ValidRuntimeMode(runtimeMode) {
				return fmt.Errorf("invalid runtime mode %q", runtimeMode)
			}
			if interactionMode != "" && !domain.ValidInteractionMode(interactionMode) {
				return fmt.Errorf("invalid interaction mode %q", interactionMode)
			}
			return st.withController(cmd, func(ctx context.Context, a *app.App) error {
				tid, err := resolveThreadID(ctx, a, args[0])
				if err != nil {
					return err
				}
				if runtimeMode != "" {
					if _, err := a.Submit(ctx, domain.ThreadRuntimeModeSetCommand{
						BaseCommand: domain.NewBaseCommand(tid, domain.CmdThreadRuntimeModeSet),
						RuntimeMode: runtimeMode,
					}); err != nil {
						return err
					}
				}
				if interactionMode != "" {
					if _, err := a.Submit(ctx, domain.ThreadInteractionModeSetCommand{
						BaseCommand:     domain.NewBaseCommand(tid, domain.CmdThreadInteractionModeSet),
						InteractionMode: interactionMode,
					}); err != nil {
						return err
					}
				}
				if err := a.Drain(ctx); err != nil {
					return err
				}
				proj, err := loadProjection(ctx, a, tid)
				if err != nil {
					return err
				}
				return st.writeResult(cmd, map[string]any{
					"threadId":        tid,
					"runtimeMode":     proj.Thread.RuntimeMode,
					"interactionMode": proj.Thread.InteractionMode,
					"thread":          proj.Thread,
				}, "Updated thread %s modes (runtime=%s, interaction=%s)\n",
					tid, proj.Thread.RuntimeMode, proj.Thread.InteractionMode)
			})
		},
	}

	cmd.Flags().StringVar(&runtimeFlag, "mode", "", "Runtime permission mode (approval-required, auto-accept-edits, auto, full-access)")
	cmd.Flags().StringVar(&interactionFlag, "interaction", "", "Interaction mode (default, plan)")
	return cmd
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
			return st.withWriter(cmd, func(ctx context.Context, a *app.App) error {
				srcProj, err := resolveThreadProjection(ctx, a, args[0])
				if err != nil {
					return err
				}
				sourceID := srcProj.Thread.ID
				sourcePoint := domain.ThreadForkSourcePoint{Type: "latest_stable"}
				if r := strings.TrimSpace(runFlag); r != "" {
					runID, err := resolveRunID(srcProj, r)
					if err != nil {
						return err
					}
					sourcePoint = domain.ThreadForkSourcePoint{Type: "run", RunID: runID}
				} else if c := strings.TrimSpace(checkpointFlag); c != "" {
					cp, err := resolveCheckpoint(srcProj.Checkpoints, c)
					if err != nil {
						return err
					}
					sourcePoint = domain.ThreadForkSourcePoint{Type: "checkpoint", CheckpointID: cp.ID}
				}

				var modelSel *domain.ModelSelection
				if strings.TrimSpace(providerFlag) != "" || strings.TrimSpace(modelFlag) != "" {
					instID := cmp.Or(domain.ProviderInstanceID(strings.TrimSpace(providerFlag)), srcProj.Thread.ProviderInstanceID)
					resolved, err := a.ResolveModelSelection(nil, instID, modelFlag)
					if err != nil {
						return err
					}
					modelSel = &resolved
				}

				res, err := a.Engine().ForkThread(ctx, domain.ThreadForkCommand{
					BaseCommand:    domain.NewBaseCommand(sourceID, domain.CmdThreadFork),
					SourceThreadID: sourceID,
					TargetThreadID: domain.NewThreadID(),
					SourcePoint:    sourcePoint,
					Title:          strings.TrimSpace(titleFlag),
					ModelSelection: modelSel,
					CreatedBy:      domain.ActorUser,
					CreationSource: domain.CreationSourceCLI,
				})
				if err = errors.Join(err, a.Drain(ctx)); err != nil {
					return err
				}

				return st.writeResult(cmd, map[string]any{
					"threadId":   res.TargetThreadID,
					"strategy":   res.Strategy,
					"transfer":   res.Transfer,
					"handoff":    res.Handoff,
					"projection": res.Projection,
				}, "Forked thread %s -> %s (strategy=%s, provider=%s)\n",
					sourceID, res.TargetThreadID, res.Strategy, res.Projection.Thread.ProviderInstanceID)
			})
		},
	}

	cmd.Flags().StringVar(&runFlag, "run", "", "Fork from a specific run ID")
	cmd.Flags().StringVar(&checkpointFlag, "checkpoint", "", "Fork from a specific checkpoint ID")
	cmd.Flags().StringVar(&providerFlag, "provider", "", "Target provider instance ID for forked thread")
	cmd.Flags().StringVar(&modelFlag, "model", "", "Target model ID for forked thread")
	cmd.Flags().StringVar(&titleFlag, "title", "", "Optional title for the forked thread")
	cmd.MarkFlagsMutuallyExclusive("run", "checkpoint")
	return cmd
}

func newThreadMergeBackCmd(st *rootState) *cobra.Command {
	var runFlag string

	cmd := &cobra.Command{
		Use:   "merge-back <fork-thread-id>",
		Short: "Hand a fork's work to its parent thread with the parent's next message",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.withWriter(cmd, func(ctx context.Context, a *app.App) error {
				forkProj, err := resolveThreadProjection(ctx, a, args[0])
				if err != nil {
					return err
				}
				forkID := forkProj.Thread.ID
				command := domain.ThreadMergeBackCommand{BaseCommand: domain.NewBaseCommand(forkID, domain.CmdThreadMergeBack)}
				if runFlag != "" {
					runID, err := resolveRunID(forkProj, runFlag)
					if err != nil {
						return err
					}
					command.SourceRunID = &runID
				}
				res, err := a.Engine().MergeBackThread(ctx, command)
				if err = errors.Join(err, a.Drain(ctx)); err != nil {
					return err
				}
				return st.writeResult(cmd, map[string]any{
					"sourceThreadId": forkID,
					"threadId":       res.TargetThreadID,
					"projection":     res.Projection,
				}, "Merged fork %s back into %s. The next message sent to %s carries the fork's work\n",
					forkID, res.TargetThreadID, res.TargetThreadID)
			})
		},
	}

	cmd.Flags().StringVar(&runFlag, "run", "", "Merge the fork only up to this completed run")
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
			return st.withWriter(cmd, func(ctx context.Context, a *app.App) error {
				tid, err := resolveThreadID(ctx, a, args[0])
				if err != nil {
					return err
				}
				modelSel, err := a.ResolveModelSelection(nil, domain.ProviderInstanceID(strings.TrimSpace(providerFlag)), modelFlag)
				if err != nil {
					return err
				}
				res, err := a.Engine().SwitchProvider(ctx, domain.ProviderSwitchCommand{
					BaseCommand:    domain.NewBaseCommand(tid, domain.CmdProviderSwitch),
					ModelSelection: modelSel,
				})
				if err = errors.Join(err, a.Drain(ctx)); err != nil {
					return err
				}
				return st.writeResult(cmd, map[string]any{
					"threadId":       tid,
					"modelSelection": modelSel,
					"strategy":       res.Strategy,
					"transfer":       res.Transfer,
					"handoff":        res.Handoff,
					"receipt":        res.Receipt,
				}, "Switched thread %s to provider %s (model=%s, strategy=%s)\n",
					tid, modelSel.InstanceID, modelSel.Model, res.Strategy)
			})
		},
	}

	cmd.Flags().StringVar(&providerFlag, "provider", "", "Target provider instance ID (required)")
	cmd.Flags().StringVar(&modelFlag, "model", "", "Optional target model ID")
	_ = cmd.MarkFlagRequired("provider")
	return cmd
}

func newThreadStopCmd(st *rootState) *cobra.Command {
	var (
		reason string
		force  bool
	)

	cmd := &cobra.Command{
		Use:   "stop <thread-id>",
		Short: "Interrupt an active turn or stop a thread",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.withController(cmd, func(ctx context.Context, a *app.App) error {
				proj, err := resolveThreadProjection(ctx, a, args[0])
				if err != nil {
					return err
				}
				tid := proj.Thread.ID
				stop, action, err := threadStopCommand(domain.BuildThreadShell(proj), reason, force)
				if err != nil {
					return err
				}
				receipt, err := a.Submit(ctx, stop)
				if err = errors.Join(err, a.Drain(ctx)); err != nil {
					return err
				}
				return st.writeResult(cmd, map[string]any{
					"threadId": tid,
					"action":   action,
					"receipt":  receipt,
				}, "Thread %s %s\n", tid, action)
			})
		},
	}

	cmd.Flags().StringVar(&reason, "reason", "", "Optional stop/interrupt reason")
	cmd.Flags().BoolVar(&force, "force", false, "End the provider process when it does not stop the running turn")
	return cmd
}

func threadStopCommand(shell domain.ThreadShell, reason string, force bool) (domain.Command, string, error) {
	switch {
	case force && shell.ActiveRunID == nil:
		return nil, "", fmt.Errorf("thread %s has no running turn to force stop", shell.ID)
	case force:
		return domain.RunForceStopCommand{
			BaseCommand: domain.NewBaseCommand(shell.ID, domain.CmdRunForceStop),
			RunID:       *shell.ActiveRunID,
			Reason:      reason,
		}, "force stopped", nil
	case shell.ActiveRunID != nil:
		return domain.RunInterruptCommand{
			BaseCommand: domain.NewBaseCommand(shell.ID, domain.CmdRunInterrupt),
			RunID:       *shell.ActiveRunID,
			Reason:      reason,
		}, "interrupted", nil
	default:
		return domain.ThreadStopCommand{
			BaseCommand:        domain.NewBaseCommand(shell.ID, domain.CmdThreadStop),
			Reason:             reason,
			StopDelegatedTasks: true,
		}, "stopped", nil
	}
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
			return st.withController(cmd, func(ctx context.Context, a *app.App) error {
				proj, err := resolveThreadProjection(ctx, a, args[0])
				if err != nil {
					return err
				}
				tid := proj.Thread.ID
				reqID, err := resolveRuntimeRequestID(proj, args[1])
				if err != nil {
					return err
				}
				var targetReq *domain.RuntimeRequest
				if idx := slices.IndexFunc(proj.RuntimeRequests, func(r domain.RuntimeRequest) bool { return r.ID == reqID }); idx >= 0 {
					cp := proj.RuntimeRequests[idx]
					targetReq = &cp
				}

				decision, err := parseApprovalDecision(approvalChoice(cmd, decisionFlag, optionFlag), targetReq)
				if err != nil {
					return err
				}

				receipt, err := a.Submit(ctx, domain.RuntimeRequestRespondCommand{
					BaseCommand: domain.NewBaseCommand(tid, domain.CmdRuntimeRequestRespond),
					RequestID:   reqID,
					Decision:    &decision,
					Feedback:    feedbackFlag,
				})
				if err = errors.Join(err, a.Drain(ctx)); err != nil {
					return err
				}
				return st.writeResult(cmd, map[string]any{
					"threadId":  tid,
					"requestId": reqID,
					"decision":  decision,
					"feedback":  feedbackFlag,
					"receipt":   receipt,
				}, "Submitted decision %q for request %s on thread %s\n", decision, reqID, tid)
			})
		},
	}

	cmd.Flags().StringVar(&decisionFlag, "decision", "", "Approval decision (accept, acceptForSession, acceptAlways, decline, cancel)")
	cmd.Flags().StringVar(&optionFlag, "option", "", "Approval option index (1-based) or label")
	cmd.Flags().StringVar(&feedbackFlag, "feedback", "", "Optional feedback message")
	cmd.MarkFlagsMutuallyExclusive("decision", "option")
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
			parsedPairs, err := parseKeyValuePairs(answerPairs, "--answer")
			if err != nil {
				return err
			}
			for k, v := range parsedPairs {
				answers[k] = v
			}
			if len(answers) == 0 {
				return fmt.Errorf("provide at least one --answer k=v or --answers-json")
			}

			return st.withController(cmd, func(ctx context.Context, a *app.App) error {
				proj, err := resolveThreadProjection(ctx, a, args[0])
				if err != nil {
					return err
				}
				tid := proj.Thread.ID
				reqID, err := resolveRuntimeRequestID(proj, args[1])
				if err != nil {
					return err
				}

				receipt, err := a.Submit(ctx, domain.RuntimeRequestRespondCommand{
					BaseCommand: domain.NewBaseCommand(tid, domain.CmdRuntimeRequestRespond),
					RequestID:   reqID,
					Answers:     answers,
				})
				if err = errors.Join(err, a.Drain(ctx)); err != nil {
					return err
				}
				return st.writeResult(cmd, map[string]any{
					"threadId":  tid,
					"requestId": reqID,
					"answers":   echoedAnswers(proj, reqID, answers),
					"receipt":   receipt,
				}, "Submitted answers for request %s on thread %s\n", reqID, tid)
			})
		},
	}

	cmd.Flags().StringVar(&answersJSON, "answers-json", "", "JSON object mapping question IDs to answers")
	cmd.Flags().StringArrayVar(&answerPairs, "answer", nil, "Answer pair in key=value format (repeatable)")
	return cmd
}

func echoedAnswers(proj domain.ThreadProjection, requestID domain.RuntimeRequestID, answers domain.UserInputAnswers) domain.UserInputAnswers {
	if slices.ContainsFunc(proj.RuntimeRequests, func(r domain.RuntimeRequest) bool {
		return r.ID == requestID && r.Kind == domain.RequestKindSecret
	}) {
		return nil
	}
	return answers
}

func newThreadDeleteCmd(st *rootState) *cobra.Command {
	var force bool

	cmd := &cobra.Command{
		Use:     "delete <thread-id>",
		Aliases: []string{"rm"},
		Short:   "Delete a thread (and clean up its hidden checkpoint refs & worktree)",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.withWriter(cmd, func(ctx context.Context, a *app.App) error {
				tid, err := resolveThreadID(ctx, a, args[0])
				if err != nil {
					return err
				}
				if force {
					_, _ = a.Engine().Dispatch(ctx, domain.ThreadStopCommand{
						BaseCommand:        domain.NewBaseCommand(tid, domain.CmdThreadStop),
						Reason:             "deleted with --force",
						StopDelegatedTasks: true,
					})
				}
				receipt, err := a.Engine().Dispatch(ctx, domain.ThreadDeleteCommand{
					BaseCommand: domain.NewBaseCommand(tid, domain.CmdThreadDelete),
				})
				if err = errors.Join(err, a.Drain(ctx)); err != nil {
					return err
				}
				return st.writeResult(cmd, map[string]any{
					"deleted":  true,
					"threadId": tid,
					"receipt":  receipt,
				}, "Deleted thread %s\n", tid)
			})
		},
	}

	cmd.Flags().BoolVar(&force, "force", false, "Force stop active runs before deleting")
	return cmd
}

func approvalChoice(cmd *cobra.Command, decision, option string) string {
	if !cmd.Flags().Changed("decision") && !cmd.Flags().Changed("option") {
		return string(domain.ApprovalAccept)
	}
	return cmp.Or(strings.TrimSpace(decision), strings.TrimSpace(option))
}

func parseApprovalDecision(raw string, req *domain.RuntimeRequest) (domain.ApprovalDecision, error) {
	if raw == "" {
		return "", errors.New("approval decision must not be blank")
	}
	options := []domain.ApprovalOption{}
	if req != nil {
		options = req.Options
	}
	if idx, err := strconv.Atoi(raw); err == nil && idx >= 1 && idx <= len(options) {
		return options[idx-1].Decision, nil
	}
	if decision, ok := approvalKeywords[strings.ToLower(strings.TrimSpace(raw))]; ok {
		offered := len(options) == 0 || decision == domain.ApprovalCancel ||
			slices.ContainsFunc(options, func(opt domain.ApprovalOption) bool { return opt.Decision == decision })
		if !offered {
			return "", fmt.Errorf("approval decision %q is not one of the options this request offers", raw)
		}
		return decision, nil
	}
	for _, opt := range options {
		if strings.EqualFold(opt.Label, raw) || strings.EqualFold(string(opt.Decision), raw) {
			return opt.Decision, nil
		}
	}
	return "", fmt.Errorf("invalid approval decision %q (expected accept, acceptForSession, acceptAlways, decline, or cancel)", raw)
}

var approvalKeywords = map[string]domain.ApprovalDecision{
	"accept": domain.ApprovalAccept, "allow": domain.ApprovalAccept, "once": domain.ApprovalAccept, "yes": domain.ApprovalAccept, "y": domain.ApprovalAccept,
	"acceptforsession": domain.ApprovalAcceptForSession, "accept-for-session": domain.ApprovalAcceptForSession, "session": domain.ApprovalAcceptForSession,
	"acceptalways": domain.ApprovalAcceptAlways, "accept-always": domain.ApprovalAcceptAlways, "always": domain.ApprovalAcceptAlways,
	"decline": domain.ApprovalDecline, "deny": domain.ApprovalDecline, "no": domain.ApprovalDecline, "n": domain.ApprovalDecline, "reject": domain.ApprovalDecline,
	"cancel": domain.ApprovalCancel, "dismiss": domain.ApprovalCancel,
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
