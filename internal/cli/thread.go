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
	"github.com/tyk-swe/xocode/internal/app/choices"
	"github.com/tyk-swe/xocode/internal/buildinfo"
	"github.com/tyk-swe/xocode/internal/client"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/export"
	"github.com/tyk-swe/xocode/internal/orchestrator"
	"github.com/tyk-swe/xocode/internal/prompt"
)

func newThreadCmd(st *rootState) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "thread",
		Short: "Create, message, inspect, fork, and control agent threads",
	}

	cmd.AddCommand(
		newInboxCmd(st, "snooze", domain.CmdThreadSnoozeSet),
		newInboxCmd(st, "unsnooze", domain.CmdThreadSnoozeSet),
		newInboxCmd(st, "read", domain.CmdThreadReadMark),
		newInboxCmd(st, "unread", domain.CmdThreadMarkUnread),
		newSearchCmd(st),
		newThreadStartCmd(st),
		newThreadSendCmd(st),
		newThreadListCmd(st),
		newThreadSessionsCmd(st),
		newThreadImportCmd(st),
		newThreadOpenCmd(st),
		newThreadShowCmd(st),
		newThreadExportCmd(st),
		newThreadRenameCmd(st),
		newThreadTagCmd(st),
		newThreadMoveCmd(st),
		newThreadHandoffCmd(st),
		newThreadAutoSettleCmd(st),
		newThreadArchiveCmd(st),
		newThreadUnarchiveCmd(st),
		newThreadSettleCmd(st),
		newThreadUnsettleCmd(st),
		newThreadModeCmd(st),
		newThreadConfigureCmd(st),
		newThreadForkCmd(st),
		newThreadMergeBackCmd(st),
		newThreadSwitchProviderCmd(st),
		newThreadStopCmd(st),
		newThreadRestartSessionCmd(st),
		newThreadCancelResumeCmd(st),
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
	var refs prompt.References
	var session sessionLaunchFlags
	var (
		projectFlag    string
		titleFlag      string
		fileFlag       string
		waitFlag       bool
		outputOnlyFlag bool
		quietFlag      bool
		inWorktreeFlag string
	)

	cmd := &cobra.Command{
		Use:   "start [prompt|-]",
		Short: "Start a new coding-agent thread (optionally with an initial prompt)",
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateWaitOutputFlags(st.asJSON, waitFlag, outputOnlyFlag); err != nil {
				return err
			}
			launch, err := session.resolve(cmd)
			if err != nil {
				return err
			}

			prompt, fromInput, err := readPromptInput(cmd, args, fileFlag)
			if err != nil {
				return err
			}
			if fromInput && prompt == "" && len(launch.Attach) == 0 && refs.Empty() {
				return fmt.Errorf("prompt must not be empty without attachments")
			}
			if launch.Scratch && strings.TrimSpace(projectFlag) != "" {
				return fmt.Errorf("--scratch picks its own project")
			}
			sharesWorktree := cmd.Flags().Changed("in-worktree")
			if sharesWorktree && (launch.Scratch || launch.Worktree != nil || launch.Branch != "" || launch.BaseRef != "" || len(launch.Models) > 1) {
				return fmt.Errorf("--in-worktree cannot be used with --worktree, --branch, --base, --scratch, or multiple --model values")
			}
			if len(launch.Models) > 1 {
				if err := validateModelThreads(launch); err != nil {
					return err
				}
			}
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				var project domain.Project
				var source domain.ThreadProjection
				if sharesWorktree {
					found, err := resolveThreadProjection(ctx, a, inWorktreeFlag)
					if err != nil {
						return err
					}
					source = found
					project.ID = source.Thread.ProjectID
				}
				if !launch.Scratch && (!sharesWorktree || strings.TrimSpace(projectFlag) != "") {
					selected, err := resolveProjectForFlag(ctx, a, projectFlag, true)
					if err != nil {
						return err
					}
					project = selected
				}

				input := app.CreateThreadInput{
					WorktreeFromThread: source.Thread.ID,
					References:         refs,
					Scratch:            launch.Scratch,
					ProjectID:          project.ID,
					Title:              titleFlag,
					ModelSelection:     launch.ModelSelection,
					RuntimeMode:        launch.RuntimeMode,
					InteractionMode:    launch.InteractionMode,
					Worktree:           launch.Worktree,
					Branch:             launch.Branch,
					BaseRef:            launch.BaseRef,
					AdditionalDirs:     launch.AddDirs,
					InitialMessage:     prompt,
					AttachmentPaths:    launch.Attach,
					Source:             domain.CreationSourceCLI,
				}
				if len(launch.Models) > 1 {
					if project.Scratch {
						return fmt.Errorf("multiple --model values need a Git project, not a scratch project")
					}
					return st.startModelThreads(ctx, cmd, a, launch.Models, input, waitFlag, waitOutputOptions{
						quiet:      quietFlag,
						outputOnly: outputOnlyFlag,
					})
				}
				proj, err := a.CreateThread(ctx, input)
				if err != nil {
					return err
				}
				if !st.asJSON && !quietFlag && !outputOnlyFlag {
					printCreationWarnings(cmd.ErrOrStderr(), proj)
					printThreadCreated(cmd.OutOrStdout(), proj)
				}
				if !waitFlag {
					if st.asJSON {
						return st.writeJSON(cmd, map[string]any{"thread": proj.Thread, "projection": proj})
					}
					if quietFlag {
						_, err := fmt.Fprintln(cmd.OutOrStdout(), proj.Thread.ID)
						return err
					}
					return nil
				}
				if len(proj.Runs) == 0 {
					stopWatching := st.watchActivity(ctx, a, cmd.ErrOrStderr(), watchOptions{
						relevant:       threadAndSubagents(proj.Thread.ID),
						progressThread: proj.Thread.ID,
						initialSeen:    snapshotSeenItems(proj),
						showProgress:   !st.asJSON && !quietFlag && !outputOnlyFlag,
					})
					drainErr := a.WaitThread(ctx, proj.Thread.ID)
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

				return st.finishAwaitedMessage(cmd, a, proj.Thread.ID, proj.Runs[0].UserMessageID, waitOutputOptions{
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

	session.bind(cmd, st)
	cmd.Flags().StringVar(&projectFlag, "project", "", "Project ID, workspace path, or title (default: current directory)")
	cmd.Flags().StringVar(&inWorktreeFlag, "in-worktree", "", "Start in the worktree of an existing thread")
	_ = cmd.RegisterFlagCompletionFunc("in-worktree", func(cmd *cobra.Command, _ []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		return st.completeThreadIDValues(cmd, toComplete)
	})
	cmd.Flags().StringVar(&titleFlag, "title", "", "Optional thread title")
	cmd.Flags().StringVarP(&fileFlag, "file", "f", "", "Read initial prompt from file (use - for stdin)")
	cmd.Flags().BoolVar(&waitFlag, "wait", true, "Wait for the initial turn to finish (pass --wait=false to return immediately)")
	cmd.Flags().BoolVar(&outputOnlyFlag, "output-only", false, "Print only the final assistant reply to stdout")
	cmd.Flags().BoolVarP(&quietFlag, "quiet", "q", false, "Suppress progress updates and status banners")
	contextFlags(cmd, &refs)
	_ = cmd.RegisterFlagCompletionFunc("project", st.completeProjectFlag)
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

func modelFlags(cmd *cobra.Command, effort string, fast bool) map[string]any {
	opts := map[string]any{}
	if effort != "" {
		opts["effort"] = effort
	}
	if cmd.Flags().Changed("fast") {
		opts["fastMode"] = fast
	}
	return opts
}

func newThreadSendCmd(st *rootState) *cobra.Command {
	var refs prompt.References
	var (
		modelFlag      string
		effortFlag     string
		fastFlag       bool
		steerFlag      bool
		queueFlag      bool
		freshFlag      bool
		fileFlag       string
		waitFlag       bool
		outputOnlyFlag bool
		quietFlag      bool
		attachFlags    []string
	)

	cmd := &cobra.Command{
		Use:               "send <thread-id> [message|-]",
		Short:             "Send a message to an existing thread",
		Args:              cobra.MinimumNArgs(1),
		ValidArgsFunction: st.completeThreadIDArg,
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
			if text == "" && len(attachFlags) == 0 && refs.Empty() {
				return fmt.Errorf("message must not be empty without attachments")
			}

			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				existingProj, err := resolveThreadProjection(ctx, a, args[0])
				if err != nil {
					return err
				}
				threadID := existingProj.Thread.ID
				if freshFlag {
					for _, req := range existingProj.RuntimeRequests {
						if req.Status == domain.RuntimeRequestPending && req.Kind == domain.RequestKindUserInput {
							return fmt.Errorf("answer the pending question before starting fresh\n%s", strings.TrimSpace(describeRequest(st.invocation(), req)))
						}
					}
				}
				initialSeen := snapshotSeenItems(existingProj)

				var modelSelOverride *domain.ModelSelection
				if flags := modelFlags(cmd, effort, fastFlag); len(flags) > 0 || strings.TrimSpace(modelFlag) != "" {
					current := existingProj.Thread.ModelSelection
					modelSelOverride = &domain.ModelSelection{InstanceID: existingProj.Thread.ProviderInstanceID, Model: cmp.Or(strings.TrimSpace(modelFlag), current.Model), Options: choices.MergeOptions(current.Options, flags)}
				}
				var mode domain.DispatchModeType
				if steerFlag {
					mode = domain.DispatchSteerActive
				} else if queueFlag {
					mode = domain.DispatchQueueAfterActive
				}
				res, err := a.SendPrompt(ctx, app.MessageInput{References: refs, ThreadID: threadID, Text: text, AttachmentPaths: attachFlags, ModelSelection: modelSelOverride, DispatchMode: mode, FreshContext: freshFlag, Source: domain.CreationSourceCLI})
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
	cmd.Flags().BoolVar(&freshFlag, "fresh", false, "Start a fresh provider session in this thread without removing earlier messages")
	cmd.Flags().StringVarP(&fileFlag, "file", "f", "", "Read message text from file (use - for stdin)")
	cmd.Flags().BoolVar(&waitFlag, "wait", true, "Wait for the resulting run to finish (pass --wait=false to return immediately)")
	cmd.Flags().BoolVar(&outputOnlyFlag, "output-only", false, "Print only the final assistant reply to stdout")
	cmd.Flags().BoolVarP(&quietFlag, "quiet", "q", false, "Suppress progress updates and status banners")
	contextFlags(cmd, &refs)
	cmd.Flags().StringArrayVar(&attachFlags, "attach", nil, "Attach an image or file to the message (repeatable)")
	cmd.MarkFlagsMutuallyExclusive("steer", "queue")
	cmd.MarkFlagsMutuallyExclusive("steer", "fresh")
	_ = cmd.RegisterFlagCompletionFunc("model", st.completeModelFlag)
	_ = cmd.RegisterFlagCompletionFunc("effort", completeEffortFlag)
	return cmd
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
	if s.ExplicitUnread {
		status += " (unread)"
	}
	if s.IsSnoozed(time.Now()) {
		status += " (snoozed until " + s.SnoozedUntil.Format(time.RFC3339) + ")"
	}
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
		projectFlag     string
		includeAll      bool
		includeArchived bool
		tagFlags        []string
		hideTagFlags    []string
	)

	cmd := &cobra.Command{
		Use:   "list",
		Short: "List threads",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			wantedTags, err := domain.NormalizeThreadTags(tagFlags)
			if err != nil {
				return fmt.Errorf("invalid --tag: %w", err)
			}
			hiddenTags, err := domain.NormalizeThreadTags(hideTagFlags)
			if err != nil {
				return fmt.Errorf("invalid --hide-tag: %w", err)
			}
			return withResolved(cmd, st.withClient, projectFlag, resolveOptionalProjectID, func(ctx context.Context, a *client.Client, projectID domain.ProjectID) error {
				includeArchivedRequested := includeAll || includeArchived
				shells, err := a.ListThreads(ctx, app.ThreadFilter{
					ProjectID:       projectID,
					IncludeArchived: includeArchivedRequested || len(hiddenTags) > 0,
				})
				if err != nil {
					return err
				}
				shells = filterThreadShellsByTags(shells, wantedTags, hiddenTags)
				if !includeArchivedRequested && len(hiddenTags) > 0 {
					shells = slices.DeleteFunc(shells, func(s domain.ThreadShell) bool {
						return s.ArchivedAt != nil
					})
				}
				projectNames := make(map[domain.ProjectID]string)
				if !st.asJSON {
					if projects, perr := a.ListProjects(ctx); perr == nil {
						for _, p := range projects {
							projectNames[p.ID] = cmp.Or(strings.TrimSpace(p.Title), string(p.ID))
						}
					}
				}
				now := time.Now()
				return writeList(st, cmd, domain.SortThreadShells(shells), "No threads found.",
					"ID\tPROJECT\tSTATUS\tBRANCH\tPROVIDER\tMODEL\tCHECKPOINTS\tUPDATED\tTAGS\tTITLE",
					func(w io.Writer, s domain.ThreadShell) {
						projName := cmp.Or(projectNames[s.ProjectID], string(s.ProjectID))
						fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\t%s\n",
							s.ID,
							truncateText(projName, 24),
							formatThreadListStatus(s),
							truncateText(formatThreadListBranch(s), 28),
							s.ProviderInstanceID,
							valueOrDash(s.ModelSelection.Model),
							s.CheckpointCount,
							formatRelativeTime(now, s.UpdatedAt),
							formatThreadListTags(s.Tags),
							truncateText(s.Title, 50))
					})
			})
		},
	}

	cmd.Flags().StringVar(&projectFlag, "project", "", "Filter by project ID, path, or title")
	cmd.Flags().BoolVar(&includeAll, "all", false, "Include archived threads")
	cmd.Flags().BoolVar(&includeArchived, "archived", false, "Include archived threads (alias for --all)")
	cmd.Flags().StringArrayVar(&tagFlags, "tag", nil, "Include only threads with the given tag (repeatable)")
	cmd.Flags().StringArrayVar(&hideTagFlags, "hide-tag", nil, "Hide threads with the given tag and their child threads (repeatable)")
	_ = cmd.RegisterFlagCompletionFunc("project", st.completeProjectFlag)
	return cmd
}

func formatThreadListTags(tags []string) string {
	clean := domain.SanitizeStoredThreadTags(tags)
	if len(clean) == 0 {
		return "-"
	}
	return truncateText(strings.Join(clean, ", "), 30)
}

func filterThreadShellsByTags(shells []domain.ThreadShell, wantedTags, hiddenTags []string) []domain.ThreadShell {
	if len(wantedTags) == 0 && len(hiddenTags) == 0 {
		return shells
	}
	hidden := domain.HiddenThreadIDs(shells, hiddenTags)
	wantedSet := make(map[string]struct{}, len(wantedTags))
	for _, tag := range wantedTags {
		wantedSet[tag] = struct{}{}
	}
	filtered := make([]domain.ThreadShell, 0, len(shells))
	for _, shell := range shells {
		if _, isHidden := hidden[shell.ID]; isHidden {
			continue
		}
		if len(wantedSet) > 0 {
			matched := false
			for _, tag := range domain.SanitizeStoredThreadTags(shell.Tags) {
				if _, ok := wantedSet[tag]; ok {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		filtered = append(filtered, shell)
	}
	return filtered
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

func newThreadOpenCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:               "open <thread-id>",
		Short:             "Open a thread in the interactive TUI",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: st.completeThreadIDArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := st.ensureInteractiveTUI(); err != nil {
				return err
			}
			return withResolved(cmd, st.withClient, args[0], resolveThreadProjection, func(ctx context.Context, a *client.Client, proj domain.ThreadProjection) error {
				backend, err := a.TUIBackend(ctx)
				if err != nil {
					return err
				}
				homeDir, _ := st.effectiveHomeDir()
				return st.cfg.tuiRunner(ctx, TUIRequest{
					Backend:        backend,
					HomeDir:        homeDir,
					InitialProject: proj.Thread.ProjectID,
					InitialThread:  proj.Thread.ID,
					Version:        buildinfo.Current().Version,
				})
			})
		},
	}
}

func newThreadShowCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:               "show <thread-id>",
		Short:             "Show full thread state, runs, tools, plans, usage, messages, checkpoints, and pending requests",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: st.completeThreadIDArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			return withResolved(cmd, st.withClient, args[0], resolveThreadProjection, func(ctx context.Context, a *client.Client, proj domain.ThreadProjection) error {
				if st.asJSON {
					return st.writeJSON(cmd, proj)
				}

				out := cmd.OutOrStdout()
				shell := domain.BuildThreadShell(proj)
				fmt.Fprintf(out, "Thread:      %s\n", proj.Thread.ID)
				fmt.Fprintf(out, "Title:       %s\n", proj.Thread.Title)
				fmt.Fprintf(out, "Project:     %s\n", proj.Thread.ProjectID)
				fmt.Fprintf(out, "Status:      %s\n", formatThreadListStatus(shell))
				if len(shell.Tags) > 0 {
					fmt.Fprintf(out, "Tags:        %s\n", strings.Join(shell.Tags, ", "))
				}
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
						if req.Status == domain.RuntimeRequestPending {
							fmt.Fprint(out, describeRequest(st.invocation(), req))
							continue
						}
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
						fmt.Fprintf(out, "  [%s]%s %s\n", m.Role, messageSender(m), m.Text)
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

func messageSender(m domain.ConversationMessage) string {
	if m.CreatedBy == "" && m.CreationSource == "" && m.SenderThreadID == nil {
		return ""
	}
	sender := cmp.Or(string(m.CreatedBy), "unknown")
	if m.CreationSource != "" {
		sender += " via " + string(m.CreationSource)
	}
	if m.SenderThreadID != nil {
		sender += " from " + string(*m.SenderThreadID)
	}
	return " (" + sender + ")"
}

func newThreadExportCmd(st *rootState) *cobra.Command {
	var (
		formatFlag      string
		outputFlag      string
		includeTools    bool
		includeThoughts bool
		sanitizeFlag    bool
	)

	cmd := &cobra.Command{
		Use:               "export <thread-id>",
		Short:             "Export a thread transcript as Markdown or JSON",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: st.completeThreadIDArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			format := strings.ToLower(strings.TrimSpace(formatFlag))
			if st.asJSON && !cmd.Flags().Changed("format") {
				format = "json"
			}
			var asJSON bool
			switch format {
			case "markdown", "md":
				asJSON = false
			case "json":
				asJSON = true
			default:
				return fmt.Errorf("unsupported format %q (use markdown, md, or json)", formatFlag)
			}

			return withResolved(cmd, st.withClient, args[0], resolveThreadProjection, func(_ context.Context, _ *client.Client, proj domain.ThreadProjection) error {
				var payload []byte
				if asJSON {
					data, err := export.MarshalPortableJSON(proj, export.JSONOptions{
						Sanitize: sanitizeFlag,
					})
					if err != nil {
						return err
					}
					payload = data
				} else {
					payload = []byte(export.Markdown(proj, export.Options{
						IncludeTools:    includeTools,
						IncludeThoughts: includeThoughts,
						Root:            proj.Thread.WorktreePath,
						Sanitize:        sanitizeFlag,
					}))
				}

				dest := strings.TrimSpace(outputFlag)
				if dest != "" && dest != "-" {
					if err := os.WriteFile(dest, payload, 0o644); err != nil {
						return fmt.Errorf("write export %q: %w", dest, err)
					}
					return nil
				}
				_, err := cmd.OutOrStdout().Write(payload)
				return err
			})
		},
	}

	cmd.Flags().StringVarP(&formatFlag, "format", "f", "markdown", "Export format (markdown, md, or json)")
	cmd.Flags().StringVarP(&outputFlag, "output", "o", "", "Write output to a file path instead of stdout")
	cmd.Flags().BoolVar(&includeTools, "include-tools", false, "Include tool calls and outputs in Markdown output")
	cmd.Flags().BoolVar(&includeThoughts, "include-thoughts", false, "Include reasoning sections in Markdown output")
	cmd.Flags().BoolVar(&sanitizeFlag, "sanitize", false, "Redact detected secrets, tokens, private keys, and local home directory paths")
	_ = cmd.RegisterFlagCompletionFunc("format", completeExportFormatFlag)
	return cmd
}

func newThreadRenameCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:               "rename <thread-id> <title>",
		Short:             "Rename a thread",
		Args:              cobra.MinimumNArgs(2),
		ValidArgsFunction: st.completeThreadIDArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			title := strings.TrimSpace(strings.Join(args[1:], " "))
			if title == "" {
				return fmt.Errorf("title must not be empty")
			}
			return withResolved(cmd, st.withClient, args[0], resolveThreadID, func(ctx context.Context, a *client.Client, tid domain.ThreadID) error {
				if _, err := a.Submit(ctx, choices.RenameThread(tid, title)); err != nil {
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

func newThreadTagCmd(st *rootState) *cobra.Command {
	var (
		addFlags    []string
		removeFlags []string
		clearFlag   bool
	)

	cmd := &cobra.Command{
		Use:               "tag <thread-id> [tag...]",
		Short:             "Set, add, remove, or clear tags on a thread",
		Args:              cobra.MinimumNArgs(1),
		ValidArgsFunction: st.completeThreadIDArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			positional := args[1:]
			hasFlags := len(addFlags) > 0 || len(removeFlags) > 0 || clearFlag
			if len(positional) > 0 && hasFlags {
				return fmt.Errorf("cannot combine positional tags with --add, --remove, or --clear")
			}
			if clearFlag && (len(addFlags) > 0 || len(removeFlags) > 0) {
				return fmt.Errorf("cannot combine --clear with --add or --remove")
			}
			if len(positional) == 0 && !hasFlags {
				return fmt.Errorf("specify tags to set, or use --add, --remove, or --clear")
			}

			var setTags, addTags, removeTags []string
			var err error
			if len(positional) > 0 {
				setTags, err = domain.NormalizeThreadTags(positional)
				if err != nil {
					return err
				}
			}
			if len(addFlags) > 0 {
				addTags, err = domain.NormalizeThreadTags(addFlags)
				if err != nil {
					return fmt.Errorf("invalid --add tag: %w", err)
				}
			}
			if len(removeFlags) > 0 {
				removeTags, err = domain.NormalizeThreadTags(removeFlags)
				if err != nil {
					return fmt.Errorf("invalid --remove tag: %w", err)
				}
			}

			return withResolved(cmd, st.withClient, args[0], resolveThreadProjection, func(ctx context.Context, a *client.Client, current domain.ThreadProjection) error {
				tid := current.Thread.ID
				var nextTags []string
				switch {
				case clearFlag:
					nextTags = nil
				case len(positional) > 0:
					nextTags = setTags
				default:
					existing := domain.SanitizeStoredThreadTags(current.Thread.Tags)
					removeSet := make(map[string]struct{}, len(removeTags))
					for _, tag := range removeTags {
						removeSet[tag] = struct{}{}
					}
					merged := make([]string, 0, len(existing)+len(addTags))
					for _, tag := range existing {
						if _, drop := removeSet[tag]; !drop {
							merged = append(merged, tag)
						}
					}
					merged = append(merged, addTags...)
					nextTags, err = domain.NormalizeThreadTags(merged)
					if err != nil {
						return err
					}
				}

				if _, err := a.Submit(ctx, choices.UpdateTags(tid, nextTags)); err != nil {
					return err
				}
				proj, err := loadProjection(ctx, a, tid)
				if err != nil {
					return err
				}
				payload := map[string]any{
					"threadId":   tid,
					"tags":       proj.Thread.Tags,
					"thread":     proj.Thread,
					"projection": proj,
				}
				if len(proj.Thread.Tags) == 0 {
					return st.writeResult(cmd, payload, "Cleared tags on thread %s\n", tid)
				}
				return st.writeResult(cmd, payload, "Updated tags on thread %s: %s\n", tid, strings.Join(proj.Thread.Tags, ", "))
			})
		},
	}

	cmd.Flags().StringArrayVar(&addFlags, "add", nil, "Add a tag to the thread (repeatable)")
	cmd.Flags().StringArrayVar(&removeFlags, "remove", nil, "Remove a tag from the thread (repeatable)")
	cmd.Flags().BoolVar(&clearFlag, "clear", false, "Remove all tags from the thread")
	return cmd
}

func newThreadMoveCmd(st *rootState) *cobra.Command {
	var (
		projectFlag   string
		directoryFlag string
	)

	cmd := &cobra.Command{
		Use:               "move <thread-id>",
		Short:             "Move a thread to another project and, optionally, another directory",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: st.completeThreadIDArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(projectFlag) == "" {
				return fmt.Errorf("--project is required")
			}
			return withResolved(cmd, st.withClient, args[0], resolveThreadProjection, func(ctx context.Context, a *client.Client, current domain.ThreadProjection) error {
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
				if err != nil {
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
	_ = cmd.RegisterFlagCompletionFunc("project", st.completeProjectFlag)
	_ = cmd.RegisterFlagCompletionFunc("directory", completeDirectoryFlag)
	return cmd
}

func newThreadAutoSettleCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:               "auto-settle <thread-id> <never|default>",
		Short:             "Set whether a thread is exempt from automatic settlement",
		Args:              cobra.ExactArgs(2),
		ValidArgsFunction: st.completeThreadAutoSettleArgs,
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
			return withResolved(cmd, st.withClient, args[0], resolveThreadID, func(ctx context.Context, a *client.Client, tid domain.ThreadID) error {
				command := choices.SetAutoSettleDisabled(tid, disabled)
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

type batchThreadItem struct {
	Input    string                 `json:"input"`
	ThreadID domain.ThreadID        `json:"threadId,omitempty"`
	OK       bool                   `json:"ok"`
	Receipt  *domain.CommandReceipt `json:"receipt,omitempty"`
	Error    string                 `json:"error,omitempty"`
}

type batchThreadResult struct {
	Action    string            `json:"action"`
	Succeeded int               `json:"succeeded"`
	Failed    int               `json:"failed"`
	Results   []batchThreadItem `json:"results"`
}

func (st *rootState) runBatchThreadAction(
	cmd *cobra.Command,
	actionName string,
	args []string,
	act func(context.Context, *client.Client, domain.ThreadID) (domain.CommandReceipt, error),
	successLine func(domain.ThreadID) string,
) error {
	return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
		results := make([]batchThreadItem, 0, len(args))
		succeeded, failed := 0, 0
		for _, raw := range args {
			tid, err := resolveThreadID(ctx, a, raw)
			if err != nil {
				failed++
				results = append(results, batchThreadItem{
					Input: raw,
					OK:    false,
					Error: err.Error(),
				})
				continue
			}
			receipt, err := act(ctx, a, tid)
			if err != nil {
				failed++
				results = append(results, batchThreadItem{
					Input:    raw,
					ThreadID: tid,
					OK:       false,
					Error:    err.Error(),
				})
				continue
			}
			succeeded++
			r := receipt
			results = append(results, batchThreadItem{
				Input:    raw,
				ThreadID: tid,
				OK:       true,
				Receipt:  &r,
			})
		}

		if st.asJSON {
			if err := st.writeJSON(cmd, batchThreadResult{
				Action:    actionName,
				Succeeded: succeeded,
				Failed:    failed,
				Results:   results,
			}); err != nil {
				return err
			}
		} else {
			for _, item := range results {
				if item.OK {
					fmt.Fprintln(cmd.OutOrStdout(), successLine(item.ThreadID))
					continue
				}
				target := item.Input
				if item.ThreadID != "" {
					target = string(item.ThreadID)
				}
				fmt.Fprintf(cmd.ErrOrStderr(), "Failed %s: %s\n", target, item.Error)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Summary: %d succeeded, %d failed\n", succeeded, failed)
		}

		if failed > 0 {
			return fmt.Errorf("%d of %d threads failed", failed, len(args))
		}
		return nil
	})
}

func (st *rootState) changeThreadState(
	actionName, field string, value bool, verb string,
	waitStatus string, quiet *bool,
	command func(domain.ThreadID) domain.Command,
) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		runOne := func(ctx context.Context, a *client.Client, tid domain.ThreadID) (domain.CommandReceipt, error) {
			receipt, err := a.Submit(ctx, command(tid))
			if err == nil {
				if waitStatus != "" {
					st.writeStatus(cmd, quiet != nil && *quiet, waitStatus, tid)
				}
				err = a.WaitEffects(ctx, receipt.CommandID)
			}
			return receipt, err
		}
		if len(args) > 1 {
			return st.runBatchThreadAction(cmd, actionName, args, runOne, func(tid domain.ThreadID) string {
				return fmt.Sprintf("%s thread %s", verb, tid)
			})
		}
		return withResolved(cmd, st.withClient, args[0], resolveThreadID, func(ctx context.Context, a *client.Client, tid domain.ThreadID) error {
			receipt, err := runOne(ctx, a, tid)
			if err != nil {
				return err
			}
			return st.writeResult(cmd, map[string]any{
				field:      value,
				"threadId": tid,
				"receipt":  receipt,
			}, "%s thread %s\n", verb, tid)
		})
	}
}

func newThreadArchiveCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:               "archive <thread-id>...",
		Short:             "Archive one or more threads",
		Args:              cobra.MinimumNArgs(1),
		ValidArgsFunction: st.completeThreadIDArgs,
		RunE: st.changeThreadState("archive", "archived", true, "Archived", "", nil, func(tid domain.ThreadID) domain.Command {
			return choices.SetArchived(tid, true)
		}),
	}
}

func newThreadSettleCmd(st *rootState) *cobra.Command {
	var quietFlag bool

	cmd := &cobra.Command{
		Use:               "settle <thread-id>...",
		Short:             "Settle one or more threads and run their project's settle scripts",
		Args:              cobra.MinimumNArgs(1),
		ValidArgsFunction: st.completeThreadIDArgs,
		RunE: st.changeThreadState("settle", "settled", true, "Settled", "Running settle scripts for thread %s...", &quietFlag, func(tid domain.ThreadID) domain.Command {
			return choices.SetSettled(tid, true)
		}),
	}

	cmd.Flags().BoolVarP(&quietFlag, "quiet", "q", false, "Suppress progress updates")
	return cmd
}

func newThreadUnsettleCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:               "unsettle <thread-id>",
		Short:             "Return a settled thread to the active list without sending a message",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: st.completeThreadIDArg,
		RunE: st.changeThreadState("unsettle", "settled", false, "Reactivated", "", nil, func(tid domain.ThreadID) domain.Command {
			return choices.SetSettled(tid, false)
		}),
	}
}

func newThreadUnarchiveCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:               "unarchive <thread-id>...",
		Short:             "Unarchive one or more threads",
		Args:              cobra.MinimumNArgs(1),
		ValidArgsFunction: st.completeThreadIDArgs,
		RunE: st.changeThreadState("unarchive", "archived", false, "Unarchived", "", nil, func(tid domain.ThreadID) domain.Command {
			return choices.SetArchived(tid, false)
		}),
	}
}

func newThreadModeCmd(st *rootState) *cobra.Command {
	var (
		runtimeFlag     string
		interactionFlag string
	)

	cmd := &cobra.Command{
		Use:               "mode <thread-id>",
		Short:             "Update a thread's permissions (runtime_mode) and/or interaction mode (interaction_mode)",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: st.completeThreadIDArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			rawRuntime := strings.TrimSpace(runtimeFlag)
			rawInteraction := strings.TrimSpace(interactionFlag)
			if rawRuntime == "" && rawInteraction == "" {
				return fmt.Errorf("provide --permissions (or --mode) and/or --interaction")
			}
			var runtimeMode domain.RuntimeMode
			if rawRuntime != "" {
				parsed, err := domain.ParseRuntimeMode(rawRuntime)
				if err != nil {
					return err
				}
				runtimeMode = parsed
			}
			var interactionMode domain.InteractionMode
			if rawInteraction != "" {
				parsed, err := domain.ParseInteractionMode(rawInteraction)
				if err != nil {
					return err
				}
				interactionMode = parsed
			}
			return withResolved(cmd, st.withClient, args[0], resolveThreadID, func(ctx context.Context, a *client.Client, tid domain.ThreadID) error {
				if _, err := a.Submit(ctx, choices.Modes(tid, runtimeMode, interactionMode)); err != nil {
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

	cmd.Flags().StringVar(&runtimeFlag, "permissions", "", "Permissions / runtime_mode ("+domain.ValidRuntimeModesDescription()+")")
	cmd.Flags().StringVar(&runtimeFlag, "mode", "", "Alias for --permissions (runtime_mode: "+domain.ValidRuntimeModesDescription()+")")
	cmd.MarkFlagsMutuallyExclusive("permissions", "mode")
	cmd.Flags().StringVar(&interactionFlag, "interaction", "", "Interaction mode / interaction_mode ("+domain.ValidInteractionModesDescription()+")")
	_ = cmd.RegisterFlagCompletionFunc("permissions", completeRuntimeModeFlag)
	_ = cmd.RegisterFlagCompletionFunc("mode", completeRuntimeModeFlag)
	_ = cmd.RegisterFlagCompletionFunc("interaction", completeInteractionModeFlag)
	return cmd
}

func newThreadConfigureCmd(st *rootState) *cobra.Command {
	var (
		providerFlag string
		modelFlag    string
		effortFlag   string
		fastFlag     bool
	)

	cmd := &cobra.Command{
		Use:               "configure <thread-id>",
		Short:             "Show a thread's provider, model, and options, or change them for its next turn",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: st.completeThreadIDArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			effort, err := domain.NormalizeEffort(effortFlag)
			if err != nil {
				return err
			}
			providerID := domain.ProviderInstanceID(strings.TrimSpace(providerFlag))
			model := strings.TrimSpace(modelFlag)
			options := modelFlags(cmd, effort, fastFlag)
			return withResolved(cmd, st.withClient, args[0], resolveThreadProjection, func(ctx context.Context, a *client.Client, proj domain.ThreadProjection) error {
				thread := proj.Thread
				switch {
				case providerID != "" && providerID != thread.ProviderInstanceID:
					if _, _, err := a.SwitchProvider(ctx, thread.ID, domain.ModelSelection{InstanceID: providerID, Model: model, Options: choices.MergeOptions(nil, options)}); err != nil {
						return err
					}
				case model != "" || len(options) > 0:
					current := thread.ModelSelection
					selection := domain.ModelSelection{InstanceID: thread.ProviderInstanceID, Model: cmp.Or(model, current.Model), Options: choices.MergeOptions(current.Options, options)}
					if _, err := a.Submit(ctx, choices.SelectModel(thread.ID, selection)); err != nil {
						return err
					}
				default:
					return writeThreadConfiguration(cmd, st, thread)
				}
				updated, err := loadProjection(ctx, a, thread.ID)
				if err != nil {
					return err
				}
				return writeThreadConfiguration(cmd, st, updated.Thread)
			})
		},
	}

	cmd.Flags().StringVar(&providerFlag, "provider", "", "Switch the thread to this provider instance ID")
	cmd.Flags().StringVar(&modelFlag, "model", "", "Model ID for the thread's next turn")
	cmd.Flags().StringVar(&effortFlag, "effort", "", "Reasoning effort level (none, minimal, low, medium, high, xhigh, max, ultra, ultrathink)")
	cmd.Flags().BoolVar(&fastFlag, "fast", false, "Enable fast mode / priority service tier when supported (pass --fast=false to turn it off)")
	_ = cmd.RegisterFlagCompletionFunc("provider", st.completeProviderFlag)
	_ = cmd.RegisterFlagCompletionFunc("model", st.completeModelFlag)
	_ = cmd.RegisterFlagCompletionFunc("effort", completeEffortFlag)
	return cmd
}

func writeThreadConfiguration(cmd *cobra.Command, st *rootState, thread domain.AppThread) error {
	parts := []string{string(thread.ProviderInstanceID) + "/" + thread.ModelSelection.Model}
	for _, key := range slices.Sorted(maps.Keys(thread.ModelSelection.Options)) {
		parts = append(parts, fmt.Sprintf("%s=%v", key, thread.ModelSelection.Options[key]))
	}
	return st.writeResult(cmd, map[string]any{
		"threadId":           thread.ID,
		"providerInstanceId": thread.ProviderInstanceID,
		"modelSelection":     thread.ModelSelection,
	}, "%s\n", strings.Join(parts, "  "))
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
		Use:               "fork <thread-id>",
		Short:             "Fork a thread from its latest stable point, a run, or a checkpoint",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: st.completeThreadIDArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			return withResolved(cmd, st.withClient, args[0], resolveThreadProjection, func(ctx context.Context, a *client.Client, srcProj domain.ThreadProjection) error {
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
					resolved := domain.ModelSelection{InstanceID: domain.ProviderInstanceID(strings.TrimSpace(providerFlag)), Model: modelFlag}
					modelSel = &resolved
				}

				res, err := a.ForkThread(ctx, app.ForkInput{
					SourceThreadID: sourceID,
					SourcePoint:    sourcePoint,
					Title:          titleFlag,
					ModelSelection: modelSel,
					Source:         domain.CreationSourceCLI,
				})
				if err != nil {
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
	_ = cmd.RegisterFlagCompletionFunc("provider", st.completeProviderFlag)
	_ = cmd.RegisterFlagCompletionFunc("model", st.completeModelFlag)
	return cmd
}

func newThreadMergeBackCmd(st *rootState) *cobra.Command {
	var runFlag string

	cmd := &cobra.Command{
		Use:               "merge-back <fork-thread-id>",
		Short:             "Hand a fork's work to its parent thread with the parent's next message",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: st.completeThreadIDArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			return withResolved(cmd, st.withClient, args[0], resolveThreadProjection, func(ctx context.Context, a *client.Client, forkProj domain.ThreadProjection) error {
				forkID := forkProj.Thread.ID
				var sourceRun *domain.RunID
				if runFlag != "" {
					runID, err := resolveRunID(forkProj, runFlag)
					if err != nil {
						return err
					}
					sourceRun = &runID
				}
				res, err := a.MergeBackThread(ctx, forkID, sourceRun)
				if err != nil {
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
		Use:               "switch-provider <thread-id>",
		Short:             "Switch a thread's provider mid-conversation (native or portable context handoff)",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: st.completeThreadIDArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(providerFlag) == "" {
				return fmt.Errorf("--provider is required")
			}
			return withResolved(cmd, st.withClient, args[0], resolveThreadID, func(ctx context.Context, a *client.Client, tid domain.ThreadID) error {
				res, modelSel, err := a.SwitchProvider(ctx, tid, domain.ModelSelection{InstanceID: domain.ProviderInstanceID(strings.TrimSpace(providerFlag)), Model: modelFlag})
				if err != nil {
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
	_ = cmd.RegisterFlagCompletionFunc("provider", st.completeProviderFlag)
	_ = cmd.RegisterFlagCompletionFunc("model", st.completeModelFlag)
	return cmd
}

func newThreadStopCmd(st *rootState) *cobra.Command {
	var (
		reason string
		force  bool
	)

	cmd := &cobra.Command{
		Use:               "stop <thread-id>",
		Short:             "Interrupt an active turn or stop a thread",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: st.completeThreadIDArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			return withResolved(cmd, st.withClient, args[0], resolveThreadProjection, func(ctx context.Context, a *client.Client, proj domain.ThreadProjection) error {
				tid := proj.Thread.ID
				stop, action, err := choices.StopCommand(domain.BuildThreadShell(proj), reason, force)
				if err != nil {
					return err
				}
				receipt, err := a.Submit(ctx, stop)
				if err == nil {
					err = a.WaitEffects(ctx, receipt.CommandID)
				}
				if err != nil {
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

func newThreadCancelResumeCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:               "cancel-resume <thread-id>",
		Short:             "Cancel a pending usage-limit auto-resume",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: st.completeThreadIDArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			return withResolved(cmd, st.withClient, args[0], resolveThreadProjection, func(ctx context.Context, a *client.Client, proj domain.ThreadProjection) error {
				tid := proj.Thread.ID
				receipt, err := a.Submit(ctx, choices.CancelResume(tid))
				if err != nil {
					return err
				}
				return st.writeResult(cmd, map[string]any{
					"threadId": tid,
					"receipt":  receipt,
				}, "Thread %s auto-resume cancelled\n", tid)
			})
		},
	}
}

func newThreadRestartSessionCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:               "restart-session <thread-id>",
		Short:             "Restart an idle thread's agent session so the next turn reloads its tools",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: st.completeThreadIDArg,
		RunE:              st.changeThreadState("restart-session", "restarted", true, "Restarted the agent session for", "", nil, choices.RestartSession),
	}
}

func newThreadApproveCmd(st *rootState) *cobra.Command {
	var (
		decisionFlag string
		optionFlag   string
		feedbackFlag string
	)

	cmd := &cobra.Command{
		Use:               "approve <thread-id> <request-id>",
		Short:             "Respond to a pending approval request on a thread",
		Args:              cobra.ExactArgs(2),
		ValidArgsFunction: st.completeThreadIDArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			return withResolved(cmd, st.withClient, args[0], resolveThreadProjection, func(ctx context.Context, a *client.Client, proj domain.ThreadProjection) error {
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
				if err != nil {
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
		Use:               "answer <thread-id> <request-id>",
		Short:             "Submit answers to a pending structured agent question",
		Args:              cobra.ExactArgs(2),
		ValidArgsFunction: st.completeThreadIDArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			answers := make(domain.UserInputAnswers)
			if strings.TrimSpace(answersJSON) != "" {
				if err := json.Unmarshal([]byte(answersJSON), &answers); err != nil {
					return fmt.Errorf("parse --answers-json: %w", err)
				}
				if answers == nil {
					answers = make(domain.UserInputAnswers)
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

			return withResolved(cmd, st.withClient, args[0], resolveThreadProjection, func(ctx context.Context, a *client.Client, proj domain.ThreadProjection) error {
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
				if err != nil {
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
		Use:               "delete <thread-id>...",
		Aliases:           []string{"rm"},
		Short:             "Delete one or more threads (and clean up hidden checkpoint refs & worktrees)",
		Args:              cobra.MinimumNArgs(1),
		ValidArgsFunction: st.completeThreadIDArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			runOne := func(ctx context.Context, a *client.Client, tid domain.ThreadID) (domain.CommandReceipt, error) {
				receipt, err := a.DeleteThread(ctx, tid, force)
				if err == nil {
					err = a.WaitEffects(ctx, receipt.CommandID)
				}
				return receipt, err
			}
			if len(args) > 1 {
				return st.runBatchThreadAction(cmd, "delete", args, runOne, func(tid domain.ThreadID) string {
					return fmt.Sprintf("Deleted thread %s", tid)
				})
			}
			return withResolved(cmd, st.withClient, args[0], resolveThreadID, func(ctx context.Context, a *client.Client, tid domain.ThreadID) error {
				receipt, err := runOne(ctx, a, tid)
				if err != nil {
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

var inboxSubcommandShort = map[string]string{
	"snooze":   "Snooze a thread until a later time",
	"unsnooze": "Unsnooze a thread",
	"read":     "Mark a thread as read",
	"unread":   "Mark a thread as unread",
}

func newInboxCmd(st *rootState, name string, action domain.CommandType) *cobra.Command {
	var until string
	cmd := &cobra.Command{Use: name + " <id>...", Short: inboxSubcommandShort[name], Args: cobra.MinimumNArgs(1), ValidArgsFunction: st.completeThreadIDArgs, RunE: func(cmd *cobra.Command, args []string) error {
		if name == "snooze" && until == "" {
			return fmt.Errorf("provide --until with a time or duration")
		}
		runOne := func(ctx context.Context, a *client.Client, id domain.ThreadID) (domain.CommandReceipt, error) {
			return a.ChangeInbox(ctx, domain.ThreadInboxInput{ThreadID: id, Action: action, Until: until})
		}
		if len(args) > 1 {
			return st.runBatchThreadAction(cmd, name, args, runOne, func(id domain.ThreadID) string {
				return fmt.Sprintf("Updated thread %s (%s)", id, name)
			})
		}
		return withResolved(cmd, st.withClient, args[0], resolveThreadID, func(ctx context.Context, a *client.Client, id domain.ThreadID) error {
			receipt, err := runOne(ctx, a, id)
			if err != nil {
				return err
			}
			return st.writeResult(cmd, receipt, "Updated thread %s (%s)\n", id, name)
		})
	}}
	if name == "snooze" {
		cmd.Flags().StringVar(&until, "until", "", "Future RFC3339 time or duration (e.g. 2h)")
	}
	return cmd
}

func newSearchCmd(st *rootState) *cobra.Command {
	var project, thread string
	var includeAll bool
	var opts orchestrator.SearchInput
	c := &cobra.Command{Use: "search <query>", Short: "Search metadata and messages, or page through matching messages in one thread", Args: cobra.MinimumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		return withResolved(cmd, st.withClient, project, resolveOptionalProjectID, func(ctx context.Context, a *client.Client, pid domain.ProjectID) error {
			in := opts
			in.IncludeArchived = opts.IncludeArchived || includeAll
			in.ProjectID, in.Query = pid, strings.Join(args, " ")
			if thread != "" {
				id, err := resolveThreadID(ctx, a, thread)
				if err != nil {
					return err
				}
				in.ThreadID = id
			}
			page, err := a.Search(ctx, in)
			if err != nil {
				return err
			}
			if st.asJSON {
				return st.writeJSON(cmd, page)
			}
			if len(page.Matches) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "No matches")
			}
			for _, hit := range page.Matches {
				fmt.Fprintf(cmd.OutOrStdout(), "%s  %s  %s %s  %s\n", hit.ThreadID, hit.Title, hit.Source, hit.MessageID, truncateText(hit.Snippet, 240))
			}
			if page.Next != 0 {
				fmt.Fprintf(cmd.ErrOrStderr(), "More results with --offset %d\n", page.Next)
			}
			return nil
		})
	}}
	f := c.Flags()
	f.StringVar(&project, "project", "", "Filter by project")
	f.StringVar(&thread, "thread", "", "Return individual messages from this thread")
	f.BoolVar(&opts.IncludeArchived, "archived", false, "Include archived threads")
	f.BoolVar(&includeAll, "all", false, "Include archived threads (alias for --archived)")
	f.IntVar(&opts.Offset, "offset", 0, "Skip matching results")
	f.IntVar(&opts.Limit, "limit", 20, "Results per page (1 to 100)")
	_ = c.RegisterFlagCompletionFunc("project", st.completeProjectFlag)
	_ = c.RegisterFlagCompletionFunc("thread", st.completeThreadIDFlag)
	return c
}

func contextFlags(c *cobra.Command, refs *prompt.References) {
	f := c.Flags()
	f.StringArrayVar(&refs.Files, "ref-file", nil, "Reference a file, line range (file#L2-L5), or directory (repeatable)")
	f.StringArrayVar(&refs.Threads, "ref-thread", nil, "Reference a thread ID or title (repeatable)")
	f.StringArrayVar(&refs.Projects, "ref-project", nil, "Reference a project (repeatable)")
	f.StringArrayVar(&refs.Models, "ref-model", nil, "Mention a model by [provider/]model (repeatable)")
	f.StringArrayVar(&refs.PRs, "ref-pr", nil, "Reference a pull request number or URL (repeatable)")
	f.StringArrayVar(&refs.Skills, "skill", nil, "Reference a local skill (repeatable)")
	f.StringArrayVar(&refs.Expand, "expand-skill", nil, "Insert a local skill's instructions (repeatable)")
	f.StringArrayVar(&refs.Quotes, "quote", nil, "Quote text (repeatable)")
	f.StringArrayVar(&refs.Comments, "diff-comment", nil, "Private JSON comment with source, file, side, start, end and comment (repeatable)")
}
