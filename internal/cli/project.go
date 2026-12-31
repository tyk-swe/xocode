package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/client"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/forge"
	"github.com/tyk-swe/xocode/internal/orchestrator"
)

func newProjectCmd(st *rootState) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "project",
		Short: "Manage local xocode project workspaces",
	}

	cmd.AddCommand(
		newProjectAddCmd(st),
		newProjectInitCmd(st),
		newProjectListCmd(st),
		newProjectShowCmd(st),
		newProjectSetCmd(st),
		newProjectRelocateCmd(st),
		newProjectTrustCmd(st),
		newProjectScriptCmd(st),
		newProjectRemoveCmd(st),
		newProjectTrackerCmd(st),
	)
	return cmd
}

type projectConfigFlags struct {
	workflowTriggers    bool
	title               string
	trackFolders        []string
	untrackFolders      []string
	ignoreRepos         []string
	unignoreRepos       []string
	worktreeBaseDir     string
	branchTemplate      string
	worktreeSubmodules  string
	sparsePatternsPath  string
	worktreeLayoutHook  string
	cleanupEnabled      bool
	cleanupInactiveDays float64
	cleanupSettled      bool
	cleanupMergedPR     bool
	cleanupProtectDirty bool
}

func bindProjectConfigFlags(cmd *cobra.Command, includeRemoval bool) *projectConfigFlags {
	f := &projectConfigFlags{}
	cmd.Flags().StringVar(&f.title, "title", "", "Optional display title for the project")
	cmd.Flags().StringArrayVar(&f.trackFolders, "track", nil, "Additional repository or folder path to track in this project (repeatable)")
	cmd.Flags().StringArrayVar(&f.ignoreRepos, "ignore-repo", nil, "Repository name or path pattern to ignore in this project (repeatable)")
	if includeRemoval {
		cmd.Flags().BoolVar(&f.workflowTriggers, "workflow-triggers", false, "Allow the current workflow definitions to run automatically for this project")
		cmd.Flags().StringArrayVar(&f.untrackFolders, "untrack", nil, "Tracked repository or folder path to remove from this project (repeatable)")
		cmd.Flags().StringArrayVar(&f.unignoreRepos, "unignore-repo", nil, "Ignored repository pattern to remove from this project (repeatable)")
	}
	cmd.Flags().StringVar(&f.worktreeBaseDir, "worktree-base", "", "Base directory for thread worktrees")
	cmd.Flags().StringVar(&f.branchTemplate, "worktree-branch-template", "", "Template for semantic worktree branch names (supports {title}, {thread}, {repo}, {short})")
	cmd.Flags().StringVar(&f.worktreeSubmodules, "worktree-submodules", "", "Submodule policy for new worktrees: none, init, or recursive")
	cmd.Flags().StringVar(&f.sparsePatternsPath, "worktree-sparse-patterns", "", "Path to a sparse-checkout patterns file for new worktrees")
	cmd.Flags().StringVar(&f.worktreeLayoutHook, "worktree-layout-hook", "", "Shell command to run once after creating a worktree (not an agent lifecycle hook)")
	cmd.Flags().BoolVar(&f.cleanupEnabled, "worktree-cleanup-enabled", false, "Enable or disable automatic worktree cleanup for this project")
	cmd.Flags().Float64Var(&f.cleanupInactiveDays, "worktree-cleanup-inactive-days", 0, "Days of thread inactivity before automatic worktree cleanup")
	cmd.Flags().BoolVar(&f.cleanupSettled, "worktree-cleanup-settled", true, "Clean worktrees when a thread settles")
	cmd.Flags().BoolVar(&f.cleanupMergedPR, "worktree-cleanup-merged-pr", true, "Clean worktrees when a linked pull request is merged")
	cmd.Flags().BoolVar(&f.cleanupProtectDirty, "worktree-cleanup-protect-dirty", true, "Skip automatic cleanup when uncommitted files or unpushed commits exist")
	return f
}

func (f *projectConfigFlags) toPatch(cmd *cobra.Command) (app.ProjectConfigPatch, error) {
	var patch app.ProjectConfigPatch
	flags := cmd.Flags()
	if flags.Changed("workflow-triggers") {
		patch.WorkflowTriggers = &f.workflowTriggers
	}
	if flags.Changed("title") {
		v := f.title
		patch.Title = &v
	}
	patch.TrackFolders = append([]string(nil), f.trackFolders...)
	patch.UntrackFolders = append([]string(nil), f.untrackFolders...)
	patch.IgnoreRepos = append([]string(nil), f.ignoreRepos...)
	patch.UnignoreRepos = append([]string(nil), f.unignoreRepos...)
	if flags.Changed("worktree-base") {
		v := f.worktreeBaseDir
		patch.WorktreeBaseDir = &v
	}
	if flags.Changed("worktree-branch-template") {
		v := f.branchTemplate
		patch.BranchTemplate = &v
	}
	if flags.Changed("worktree-submodules") {
		mode := domain.WorktreeSubmoduleMode(strings.TrimSpace(f.worktreeSubmodules))
		if !domain.ValidWorktreeSubmoduleMode(mode) {
			return app.ProjectConfigPatch{}, fmt.Errorf("invalid --worktree-submodules %q: expected none, init, or recursive", f.worktreeSubmodules)
		}
		patch.WorktreeSubmodules = &mode
	}
	if flags.Changed("worktree-sparse-patterns") {
		v := f.sparsePatternsPath
		patch.SparsePatternsPath = &v
	}
	if flags.Changed("worktree-layout-hook") {
		v := f.worktreeLayoutHook
		patch.WorktreeLayoutHook = &v
	}
	if flags.Changed("worktree-cleanup-enabled") {
		v := f.cleanupEnabled
		patch.CleanupEnabled = &v
	}
	if flags.Changed("worktree-cleanup-inactive-days") {
		v := f.cleanupInactiveDays
		patch.CleanupInactiveDays = &v
	}
	if flags.Changed("worktree-cleanup-settled") {
		v := f.cleanupSettled
		patch.CleanupSettled = &v
	}
	if flags.Changed("worktree-cleanup-merged-pr") {
		v := f.cleanupMergedPR
		patch.CleanupMergedPR = &v
	}
	if flags.Changed("worktree-cleanup-protect-dirty") {
		v := f.cleanupProtectDirty
		patch.CleanupProtectDirty = &v
	}
	return patch, nil
}

func (f *projectConfigFlags) hasNonTitleChanges(cmd *cobra.Command) bool {
	flags := cmd.Flags()
	for _, name := range []string{
		"workflow-triggers",
		"worktree-base",
		"worktree-branch-template",
		"worktree-submodules",
		"worktree-sparse-patterns",
		"worktree-layout-hook",
		"worktree-cleanup-enabled",
		"worktree-cleanup-inactive-days",
		"worktree-cleanup-settled",
		"worktree-cleanup-merged-pr",
		"worktree-cleanup-protect-dirty",
	} {
		if flags.Changed(name) {
			return true
		}
	}
	return len(f.trackFolders) > 0 || len(f.untrackFolders) > 0 || len(f.ignoreRepos) > 0 || len(f.unignoreRepos) > 0
}

func newProjectAddCmd(st *rootState) *cobra.Command {
	var flags *projectConfigFlags

	cmd := &cobra.Command{
		Use:   "add <path>",
		Short: "Register a local repository or multi-repo folder as a xocode project",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			patch, err := flags.toPatch(cmd)
			if err != nil {
				return err
			}
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				proj, created, err := a.RegisterProjectWithOptions(ctx, args[0], patch)
				if err != nil {
					return err
				}
				action := "Added"
				if !created {
					action = "Existing"
				}
				return st.writeResult(cmd, map[string]any{"project": proj, "created": created},
					"%s project %s (%s) at %s\n", action, proj.Title, proj.ID, proj.WorkspaceRoot)
			})
		},
	}

	flags = bindProjectConfigFlags(cmd, false)
	return cmd
}

func newProjectInitCmd(st *rootState) *cobra.Command {
	var force bool

	cmd := &cobra.Command{
		Use:   "init [path]",
		Short: "Scaffold a starter AGENTS.md instructions file for a repository",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			target := ""
			if len(args) > 0 {
				target = args[0]
			}
			res, err := config.ScaffoldProjectInstructions(target, force)
			if err != nil {
				return err
			}
			action := "Created"
			if res.Overwritten {
				action = "Overwrote"
			}
			return st.writeResult(cmd, res, "%s %s\n", action, res.Path)
		},
	}

	cmd.Flags().BoolVar(&force, "force", false, "Overwrite an existing AGENTS.md file")
	return cmd
}

type projectListItem struct {
	domain.Project
	WorkspaceHealth app.WorkspaceHealthStatus `json:"workspaceHealth"`
}

func newProjectListCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List registered xocode projects",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				projects, err := a.ListProjects(ctx)
				if err != nil {
					return err
				}
				items := make([]projectListItem, 0, len(projects))
				for _, p := range projects {
					health := app.WorkspaceHealthReachable
					if shown, showErr := a.ShowProject(ctx, p.ID); showErr == nil && shown.WorkspaceHealth != "" {
						health = shown.WorkspaceHealth
					}
					items = append(items, projectListItem{
						Project:         p,
						WorkspaceHealth: health,
					})
				}
				return writeList(st, cmd, items,
					"No projects registered. Run `xocode project add <path>` to add one.",
					"ID\tTITLE\tSTATUS\tAUTO-PULL\tWORKSPACE",
					func(w io.Writer, p projectListItem) {
						autoPull := "off"
						if p.DefaultAutoPull != nil && *p.DefaultAutoPull {
							autoPull = "on"
						}
						fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", p.ID, p.Title, p.WorkspaceHealth, autoPull, p.WorkspaceRoot)
					})
			})
		},
	}
}

func newProjectRemoveCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:     "remove <id-or-path>",
		Aliases: []string{"rm", "delete"},
		Short:   "Unregister a project by ID, path, or title",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				proj, err := a.ResolveProject(ctx, args[0])
				if err != nil {
					return err
				}
				if err := a.RemoveProject(ctx, proj); err != nil {
					return err
				}
				return st.writeResult(cmd, map[string]any{"removed": true, "project": proj},
					"Removed project %s (%s)\n", proj.Title, proj.ID)
			})
		},
	}
}

func newProjectTrackerCmd(st *rootState) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "tracker",
		Short: "Configure, list, or remove Linear and Jira issue tracker bindings for a project",
	}
	cmd.AddCommand(
		newProjectTrackerListCmd(st),
		newProjectTrackerLinearCmd(st),
		newProjectTrackerJiraCmd(st),
		newProjectTrackerRemoveCmd(st),
		newProjectTrackerClearCmd(st),
	)
	return cmd
}

func newProjectTrackerListCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:   "list [id-or-path]",
		Short: "List configured issue tracker bindings for a project",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				proj, err := resolveProjectArg(ctx, a, args)
				if err != nil {
					return err
				}
				trackers := proj.EffectiveIssueTrackers()
				if st.asJSON {
					if trackers == nil {
						trackers = []domain.IssueTracker{}
					}
					return st.writeJSON(cmd, map[string]any{"project": proj, "trackers": trackers})
				}
				out := cmd.OutOrStdout()
				if len(trackers) == 0 {
					fmt.Fprintln(out, "No issue trackers configured (using git host).")
					return nil
				}
				return writeIssueTrackersTable(out, trackers)
			})
		},
	}
}

func writeIssueTrackersTable(out io.Writer, trackers []domain.IssueTracker) error {
	tw := newTabWriter(out)
	fmt.Fprintln(tw, "KIND\tSITE\tEMAIL\tSCOPES")
	for _, t := range trackers {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", t.Kind, valueOrDash(t.Site), valueOrDash(t.Email), strings.Join(t.Scopes(), ", "))
	}
	return tw.Flush()
}

func newProjectTrackerLinearCmd(st *rootState) *cobra.Command {
	var team string
	var additionalScopes []string
	cmd := &cobra.Command{
		Use:   "linear <id-or-path>",
		Short: "Add or update a Linear tracker binding for a project, reading a personal API key from stdin",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			tracker, err := forge.LinearTracker(team)
			if err != nil {
				return err
			}
			if len(additionalScopes) > 0 {
				tracker, err = forge.WithAdditionalScopes(tracker, additionalScopes)
				if err != nil {
					return err
				}
			}
			return setProjectTracker(st, cmd, args[0], tracker, "Linear API key")
		},
	}
	cmd.Flags().StringVar(&team, "team", "", "Key of the Linear team, like ENG")
	cmd.Flags().StringSliceVar(&additionalScopes, "additional-scope", nil, "Additional Linear team keys, like INFRA")
	_ = cmd.MarkFlagRequired("team")
	return cmd
}

func newProjectTrackerJiraCmd(st *rootState) *cobra.Command {
	var site, project, email string
	var additionalScopes []string
	cmd := &cobra.Command{
		Use:   "jira <id-or-path>",
		Short: "Add or update a Jira Cloud tracker binding for a project, reading an API token from stdin",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			tracker, err := forge.JiraTracker(site, project, email)
			if err != nil {
				return err
			}
			if len(additionalScopes) > 0 {
				tracker, err = forge.WithAdditionalScopes(tracker, additionalScopes)
				if err != nil {
					return err
				}
			}
			return setProjectTracker(st, cmd, args[0], tracker, "Jira API token")
		},
	}
	cmd.Flags().StringVar(&site, "site", "", "Jira Cloud site, like your-team.atlassian.net")
	cmd.Flags().StringVar(&project, "project", "", "Key of the Jira project, like WEB")
	cmd.Flags().StringVar(&email, "email", "", "Email address of the Atlassian account the API token belongs to")
	cmd.Flags().StringSliceVar(&additionalScopes, "additional-scope", nil, "Additional Jira project keys, like OPS")
	for _, name := range []string{"site", "project", "email"} {
		_ = cmd.MarkFlagRequired(name)
	}
	return cmd
}

func newProjectTrackerRemoveCmd(st *rootState) *cobra.Command {
	var kind, site, scope string
	cmd := &cobra.Command{
		Use:   "remove <id-or-path>",
		Short: "Remove one issue tracker binding or a single scope without affecting other trackers",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				proj, err := a.ResolveProject(ctx, args[0])
				if err != nil {
					return err
				}
				updated, err := a.RemoveIssueTracker(ctx, proj, app.RemoveIssueTrackerInput{
					Kind:  domain.IssueTrackerKind(kind),
					Site:  site,
					Scope: scope,
				})
				if err != nil {
					return err
				}
				remaining := updated.EffectiveIssueTrackers()
				if len(remaining) == 0 {
					return st.writeResult(cmd, map[string]any{"project": updated},
						"Removed issue tracker from %s (no issue trackers configured; using git host)\n", updated.Title)
				}
				return st.writeResult(cmd, map[string]any{"project": updated},
					"Updated issue trackers for %s (%s)\n", updated.Title, trackerSummary(remaining))
			})
		},
	}
	cmd.Flags().StringVar(&kind, "kind", "", "Tracker kind to remove: linear or jira")
	cmd.Flags().StringVar(&site, "site", "", "Jira Cloud site to remove, like your-team.atlassian.net")
	cmd.Flags().StringVar(&scope, "scope", "", "Single team or project scope to remove from a tracker binding")
	return cmd
}

func readToken(cmd *cobra.Command, name string) (string, error) {
	in := cmd.InOrStdin()
	if f, ok := in.(*os.File); ok {
		if info, err := f.Stat(); err == nil && info.Mode()&os.ModeCharDevice != 0 {
			return "", fmt.Errorf("pipe the %s on stdin so it is not echoed, for example from a password manager or `read -s`", name)
		}
	}
	data, err := io.ReadAll(io.LimitReader(in, 64<<10))
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", fmt.Errorf("no %s on stdin", name)
	}
	return token, nil
}

func setProjectTracker(st *rootState, cmd *cobra.Command, ref string, tracker domain.IssueTracker, tokenName string) error {
	token, err := readToken(cmd, tokenName)
	if err != nil {
		return err
	}
	return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
		proj, err := a.ResolveProject(ctx, ref)
		if err != nil {
			return err
		}
		updated, err := a.SetIssueTracker(ctx, proj, tracker, token)
		if err != nil {
			return err
		}
		trackers := updated.EffectiveIssueTrackers()
		if len(trackers) > 1 {
			return st.writeResult(cmd, map[string]any{"project": updated},
				"Configured %s for %s (configured trackers: %s)\n", trackerLabel(tracker), updated.Title, trackerSummary(trackers))
		}
		return st.writeResult(cmd, map[string]any{"project": updated},
			"Configured %s for %s\n", trackerLabel(tracker), updated.Title)
	})
}

func trackerLabel(t domain.IssueTracker) string {
	scopes := t.Scopes()
	joined := strings.Join(scopes, ", ")
	if t.Kind == domain.IssueTrackerJira {
		if len(scopes) > 1 {
			return fmt.Sprintf("Jira projects %s on %s", joined, t.Site)
		}
		return fmt.Sprintf("Jira project %s on %s", t.Scope, t.Site)
	}
	if len(scopes) > 1 {
		return "Linear teams " + joined
	}
	return "Linear team " + t.Scope
}

func trackerSummary(trackers []domain.IssueTracker) string {
	labels := make([]string, 0, len(trackers))
	for _, t := range trackers {
		labels = append(labels, trackerLabel(t))
	}
	return strings.Join(labels, "; ")
}

func newProjectTrackerClearCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:   "clear <id-or-path>",
		Short: "Remove all configured issue trackers and delete all stored tracker tokens for a project",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				proj, err := a.ResolveProject(ctx, args[0])
				if err != nil {
					return err
				}
				updated, err := a.ClearIssueTracker(ctx, proj)
				if err != nil {
					return err
				}
				return st.writeResult(cmd, map[string]any{"project": updated}, "Removed all issue trackers for %s (using git host)\n", updated.Title)
			})
		},
	}
}

func resolveProjectArg(ctx context.Context, a *client.Client, args []string) (domain.Project, error) {
	if len(args) > 0 && strings.TrimSpace(args[0]) != "" {
		return a.ResolveProject(ctx, args[0])
	}
	return resolveProjectForFlag(ctx, a, "", false)
}

func formatModelSelection(sel domain.ModelSelection) string {
	if sel.InstanceID == "" && sel.Model == "" {
		return "-"
	}
	if sel.InstanceID == "" {
		return sel.Model
	}
	if sel.Model == "" {
		return string(sel.InstanceID)
	}
	return fmt.Sprintf("%s/%s", sel.InstanceID, sel.Model)
}

func repoTrustStatus(settings config.ResolvedProjectSettings) string {
	if !settings.RepoConfigFound || settings.RepoScriptsHash == "" {
		return "n/a"
	}
	if settings.RepoScriptsTrusted {
		return "trusted"
	}
	return "untrusted"
}

func workflowTriggerStatus(proj domain.Project) string {
	if len(proj.TrustedWorkflowTriggers) == 0 {
		return "disabled"
	}
	return fmt.Sprintf("enabled (%d approved)", len(proj.TrustedWorkflowTriggers))
}

func newProjectShowCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:   "show [id-or-path]",
		Short: "Show effective project settings with source tiers and merged lifecycle scripts and hooks",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				proj, err := resolveProjectArg(ctx, a, args)
				if err != nil {
					return err
				}
				res, err := a.ShowProject(ctx, proj.ID)
				if err != nil {
					return err
				}
				if st.asJSON {
					return st.writeJSON(cmd, res)
				}
				out := cmd.OutOrStdout()
				fmt.Fprintf(out, "Project:           %s (%s)\n", res.Project.Title, res.Project.ID)
				fmt.Fprintf(out, "Workspace:         %s\n", res.Project.WorkspaceRoot)
				if res.WorkspaceHealth == app.WorkspaceHealthMissing {
					fmt.Fprintf(out, "Workspace Health:  %s (%s)\n", res.WorkspaceHealth, res.MissingWorkspacePath)
					fmt.Fprintf(out, "Recovery:          Reconnect the drive or run `xocode project relocate %s <new-path>`\n", res.Project.ID)
				} else {
					fmt.Fprintf(out, "Workspace Health:  %s\n", res.WorkspaceHealth)
				}
				fmt.Fprintf(out, "Repo Config:       %s\n", valueOrDash(res.Settings.RepoConfigPath))
				fmt.Fprintf(out, "Repo Trust:        %s\n", repoTrustStatus(res.Settings))
				fmt.Fprintf(out, "Workflow Triggers: %s\n", workflowTriggerStatus(res.Project))
				fmt.Fprintln(out)
				fmt.Fprintln(out, "Settings:")
				tw := newTabWriter(out)
				fmt.Fprintln(tw, "SETTING\tVALUE\tSOURCE")
				fmt.Fprintf(tw, "default_model\t%s\t%s\n", formatModelSelection(res.Settings.DefaultModelSelection.Value), res.Settings.DefaultModelSelection.Source)
				fmt.Fprintf(tw, "default_use_worktree\t%t\t%s\n", res.Settings.DefaultUseWorktree.Value, res.Settings.DefaultUseWorktree.Source)
				fmt.Fprintf(tw, "default_start_from_origin\t%t\t%s\n", res.Settings.DefaultStartFromOrigin.Value, res.Settings.DefaultStartFromOrigin.Source)
				fmt.Fprintf(tw, "default_auto_pull\t%t\t%s\n", res.Settings.DefaultAutoPull.Value, res.Settings.DefaultAutoPull.Source)
				fmt.Fprintf(tw, "worktree_base_dir\t%s\t%s\n", valueOrDash(res.Settings.WorktreeBaseDir.Value), res.Settings.WorktreeBaseDir.Source)
				fmt.Fprintf(tw, "worktree_branch_template\t%s\t%s\n", valueOrDash(res.Settings.WorktreeBranchTemplate.Value), res.Settings.WorktreeBranchTemplate.Source)
				fmt.Fprintf(tw, "worktree_submodules\t%s\t%s\n", res.Settings.WorktreeSubmodules.Value, res.Settings.WorktreeSubmodules.Source)
				fmt.Fprintf(tw, "worktree_sparse_patterns_path\t%s\t%s\n", valueOrDash(res.Settings.WorktreeSparsePatterns.Value), res.Settings.WorktreeSparsePatterns.Source)
				fmt.Fprintf(tw, "worktree_layout_hook\t%s\t%s\n", valueOrDash(res.Settings.WorktreeLayoutHook.Value), res.Settings.WorktreeLayoutHook.Source)
				fmt.Fprintf(tw, "worktree_cleanup_enabled\t%t\t%s\n", res.Settings.WorktreeCleanup.Enabled.Value, res.Settings.WorktreeCleanup.Enabled.Source)
				fmt.Fprintf(tw, "worktree_cleanup_inactive_days\t%s\t%s\n", strconv.FormatFloat(res.Settings.WorktreeCleanup.InactiveAfterDays.Value, 'g', -1, 64), res.Settings.WorktreeCleanup.InactiveAfterDays.Source)
				fmt.Fprintf(tw, "worktree_cleanup_settled\t%t\t%s\n", res.Settings.WorktreeCleanup.CleanSettled.Value, res.Settings.WorktreeCleanup.CleanSettled.Source)
				fmt.Fprintf(tw, "worktree_cleanup_merged_pr\t%t\t%s\n", res.Settings.WorktreeCleanup.CleanMergedPR.Value, res.Settings.WorktreeCleanup.CleanMergedPR.Source)
				fmt.Fprintf(tw, "worktree_cleanup_protect_dirty\t%t\t%s\n", res.Settings.WorktreeCleanup.ProtectDirty.Value, res.Settings.WorktreeCleanup.ProtectDirty.Source)
				if err := tw.Flush(); err != nil {
					return err
				}

				fmt.Fprintf(out, "\nRepositories (%d):\n", len(res.Project.Repositories))
				if len(res.Project.Repositories) == 0 {
					fmt.Fprintln(out, "  None discovered.")
				} else {
					rtw := newTabWriter(out)
					fmt.Fprintln(rtw, "NAME\tTRACKED\tPATH")
					for _, r := range res.Project.Repositories {
						fmt.Fprintf(rtw, "%s\t%t\t%s\n", r.Name, r.Tracked, r.Path)
					}
					if err := rtw.Flush(); err != nil {
						return err
					}
				}
				if len(res.Project.TrackedFolders) > 0 {
					fmt.Fprintf(out, "\nTracked Folders (%d):\n", len(res.Project.TrackedFolders))
					for _, folder := range res.Project.TrackedFolders {
						fmt.Fprintf(out, "  %s\n", folder)
					}
				}
				if len(res.Project.IgnoredRepos) > 0 {
					fmt.Fprintf(out, "\nIgnored Repos (%d):\n", len(res.Project.IgnoredRepos))
					for _, pattern := range res.Project.IgnoredRepos {
						fmt.Fprintf(out, "  %s\n", pattern)
					}
				}

				trackers := res.Project.EffectiveIssueTrackers()
				fmt.Fprintf(out, "\nIssue Trackers (%d):\n", len(trackers))
				if len(trackers) == 0 {
					fmt.Fprintln(out, "  None configured (using git host).")
				} else if err := writeIssueTrackersTable(out, trackers); err != nil {
					return err
				}

				fmt.Fprintf(out, "\nScripts (%d):\n", len(res.Settings.Scripts))
				if len(res.Settings.Scripts) == 0 {
					fmt.Fprintln(out, "  None configured.")
				} else {
					stw := newTabWriter(out)
					fmt.Fprintln(stw, "NAME\tSOURCE\tSETUP\tSETTLE\tASYNC\tSTOP-ON-SETTLE\tCOMMAND")
					for _, s := range res.Settings.Scripts {
						fmt.Fprintf(stw, "%s\t%s\t%t\t%t\t%t\t%t\t%s\n",
							s.Name, s.Source, s.Setup, s.Settle, s.Async, s.StopOnSettle, s.Command)
					}
					if err := stw.Flush(); err != nil {
						return err
					}
				}

				fmt.Fprintf(out, "\nLifecycle Hooks (%d):\n", len(res.Settings.Hooks))
				if len(res.Settings.Hooks) == 0 {
					fmt.Fprintln(out, "  None configured.")
					return nil
				}
				htw := newTabWriter(out)
				fmt.Fprintln(htw, "NAME\tSOURCE\tSTATUS\tEVENT\tMATCHER\tTIMEOUT\tBLOCKING\tCOMMAND")
				for _, h := range res.Settings.Hooks {
					status := "active"
					if h.Source == config.TierRepo && !res.Settings.RepoScriptsTrusted {
						status = "untrusted"
					}
					fmt.Fprintf(htw, "%s\t%s\t%s\t%s\t%s\t%s\t%t\t%s\n",
						h.Name, h.Source, status, h.Event, valueOrDash(h.Matcher), h.EffectiveTimeout(), h.Blocking, h.Command)
				}
				return htw.Flush()
			})
		},
	}
}

type projectRelocateOutput struct {
	app.ProjectShowResult
	RepoScriptsTrustCleared      bool `json:"repoScriptsTrustCleared,omitempty"`
	WorkflowTriggersTrustCleared bool `json:"workflowTriggersTrustCleared,omitempty"`
}

func newProjectRelocateCmd(st *rootState) *cobra.Command {
	var expectMissingRoot string

	cmd := &cobra.Command{
		Use:   "relocate <id-or-path> <new-path>",
		Short: "Update a project's workspace path in place while preserving its threads",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				proj, err := a.ResolveProject(ctx, args[0])
				if err != nil {
					return err
				}
				oldRoot := proj.WorkspaceRoot
				hadRepoTrust := proj.TrustedRepoScripts != nil
				hadWorkflowTrust := len(proj.TrustedWorkflowTriggers) > 0
				res, err := a.RelocateProject(ctx, orchestrator.RelocateProjectInput{
					ProjectID:                    proj.ID,
					NewWorkspaceRoot:             args[1],
					ExpectedMissingWorkspaceRoot: expectMissingRoot,
				})
				if err != nil {
					return err
				}
				moved := res.Project.WorkspaceRoot != oldRoot
				repoTrustCleared := moved && hadRepoTrust && res.Project.TrustedRepoScripts == nil
				workflowTrustCleared := moved && hadWorkflowTrust && len(res.Project.TrustedWorkflowTriggers) == 0
				payload := projectRelocateOutput{
					ProjectShowResult:            res,
					RepoScriptsTrustCleared:      repoTrustCleared,
					WorkflowTriggersTrustCleared: workflowTrustCleared,
				}
				if st.asJSON {
					return st.writeJSON(cmd, payload)
				}
				out := cmd.OutOrStdout()
				fmt.Fprintf(out, "Relocated project %s (%s) from %s to %s\n",
					res.Project.Title, res.Project.ID, oldRoot, res.Project.WorkspaceRoot)
				if repoTrustCleared || workflowTrustCleared {
					fmt.Fprintf(out, "%s\n", formatCLIRelocateTrustNotice(res.Project.ID, repoTrustCleared, workflowTrustCleared))
				}
				return nil
			})
		},
	}

	cmd.Flags().StringVar(&expectMissingRoot, "expect-missing-root", "", "Require the project's current workspace root to match this missing path before relocating")
	return cmd
}

func formatCLIRelocateTrustNotice(projectID domain.ProjectID, repoCleared, workflowCleared bool) string {
	switch {
	case repoCleared && workflowCleared:
		return fmt.Sprintf("Notice: repo script trust and workflow trigger trust were cleared. Run `xocode project trust %s` to re-enable repo script trust.", projectID)
	case repoCleared:
		return fmt.Sprintf("Notice: repo script trust was cleared. Run `xocode project trust %s` to re-enable trust.", projectID)
	default:
		return fmt.Sprintf("Notice: workflow trigger trust was cleared. Run `xocode project trust %s` or re-approve workflow triggers on next run.", projectID)
	}
}

func newProjectSetCmd(st *rootState) *cobra.Command {
	var (
		cfgFlags             *projectConfigFlags
		providerID           string
		model                string
		clearModel           bool
		useWorktree          bool
		clearUseWorktree     bool
		startFromOrigin      bool
		clearStartFromOrigin bool
		autoPull             bool
		clearAutoPull        bool
	)

	cmd := &cobra.Command{
		Use:     "set <id-or-path>",
		Aliases: []string{"config"},
		Short:   "Update local project overrides, tracked repositories, and worktree policies without modifying xocode.toml",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.CalledAs() == "config" {
				fmt.Fprintln(cmd.ErrOrStderr(), "Warning: `xocode project config` is deprecated; use `xocode project set` instead.")
			}

			patch, err := cfgFlags.toPatch(cmd)
			if err != nil {
				return err
			}
			titleChanged := cmd.Flags().Changed("title")
			if titleChanged && strings.TrimSpace(cfgFlags.title) == "" {
				return fmt.Errorf("project title cannot be blank")
			}

			update := app.ProjectSettingsUpdate{
				ClearModel:           clearModel,
				ClearUseWorktree:     clearUseWorktree,
				ClearStartFromOrigin: clearStartFromOrigin,
				ClearAutoPull:        clearAutoPull,
			}
			hasSettingsChanges := clearModel || clearUseWorktree || clearStartFromOrigin || clearAutoPull
			if cmd.Flags().Changed("provider") {
				id := domain.ProviderInstanceID(strings.TrimSpace(providerID))
				update.Provider = &id
				hasSettingsChanges = true
			}
			if cmd.Flags().Changed("model") {
				update.Model = &model
				hasSettingsChanges = true
			}
			if cmd.Flags().Changed("use-worktree") {
				update.UseWorktree = &useWorktree
				hasSettingsChanges = true
			}
			if cmd.Flags().Changed("start-from-origin") {
				update.StartFromOrigin = &startFromOrigin
				hasSettingsChanges = true
			}
			if cmd.Flags().Changed("auto-pull") {
				update.AutoPull = &autoPull
				hasSettingsChanges = true
			}

			hasConfigChanges := cfgFlags.hasNonTitleChanges(cmd)
			if titleChanged && !hasConfigChanges {
				v := cfgFlags.title
				update.Title = &v
				patch.Title = nil
				hasSettingsChanges = true
			}
			if !hasConfigChanges && !hasSettingsChanges {
				return fmt.Errorf("specify at least one setting flag (for example --title, --provider, --model, --use-worktree, --worktree-submodules, or --track)")
			}

			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				proj, err := a.ResolveProject(ctx, args[0])
				if err != nil {
					return err
				}
				if hasConfigChanges {
					if _, err := a.ConfigureProject(ctx, proj.ID, patch); err != nil {
						return err
					}
				}
				var res app.ProjectShowResult
				if hasSettingsChanges {
					update.ProjectID = proj.ID
					res, err = a.UpdateProjectSettings(ctx, update)
					if err != nil {
						return err
					}
				} else {
					res, err = a.ShowProject(ctx, proj.ID)
					if err != nil {
						return err
					}
				}
				return st.writeResult(cmd, res, "Updated settings for project %s (%s)\n", res.Project.Title, res.Project.ID)
			})
		},
	}

	cfgFlags = bindProjectConfigFlags(cmd, true)
	cmd.Flags().StringVar(&providerID, "provider", "", "Set local default provider instance override")
	cmd.Flags().StringVar(&model, "model", "", "Set local default model override")
	cmd.Flags().BoolVar(&clearModel, "clear-model", false, "Clear local default model selection override")
	cmd.Flags().BoolVar(&useWorktree, "use-worktree", false, "Set local default_use_worktree override")
	cmd.Flags().BoolVar(&clearUseWorktree, "clear-use-worktree", false, "Clear local default_use_worktree override")
	cmd.Flags().BoolVar(&startFromOrigin, "start-from-origin", false, "Set local default_start_from_origin override")
	cmd.Flags().BoolVar(&clearStartFromOrigin, "clear-start-from-origin", false, "Clear local default_start_from_origin override")
	cmd.Flags().BoolVar(&autoPull, "auto-pull", false, "Set local default_auto_pull override")
	cmd.Flags().BoolVar(&clearAutoPull, "clear-auto-pull", false, "Clear local default_auto_pull override")
	return cmd
}

func newProjectTrustCmd(st *rootState) *cobra.Command {
	var revoke bool

	cmd := &cobra.Command{
		Use:   "trust [id-or-path]",
		Short: "Approve or revoke execution of checked-in xocode.toml lifecycle scripts and hooks",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				proj, err := resolveProjectArg(ctx, a, args)
				if err != nil {
					return err
				}
				res, err := a.TrustProjectRepoScripts(ctx, proj.ID, revoke)
				if err != nil {
					return err
				}
				if revoke {
					return st.writeResult(cmd, res, "Revoked trust for repo scripts and lifecycle hooks for project %s (%s)\n", res.Project.Title, res.Project.ID)
				}
				return st.writeResult(cmd, res, "Trusted %d repo script(s) and %d lifecycle hook(s) for project %s (%s)\n", res.ScriptCount, res.HookCount, res.Project.Title, res.Project.ID)
			})
		},
	}

	cmd.Flags().BoolVar(&revoke, "revoke", false, "Revoke trust for checked-in xocode.toml scripts and lifecycle hooks")
	return cmd
}

func newProjectScriptCmd(st *rootState) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "script",
		Short: "Manage local project lifecycle scripts",
	}
	cmd.AddCommand(
		newProjectScriptListCmd(st),
		newProjectScriptAddCmd(st),
		newProjectScriptRemoveCmd(st),
	)
	return cmd
}

func newProjectScriptListCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:     "list [id-or-path]",
		Aliases: []string{"ls"},
		Short:   "List merged checked-in and local lifecycle scripts for a project",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				proj, err := resolveProjectArg(ctx, a, args)
				if err != nil {
					return err
				}
				res, err := a.ShowProject(ctx, proj.ID)
				if err != nil {
					return err
				}
				return writeList(st, cmd, res.Settings.Scripts,
					"No scripts configured for this project.",
					"NAME\tSOURCE\tSETUP\tSETTLE\tASYNC\tSTOP-ON-SETTLE\tCOMMAND",
					func(w io.Writer, s config.ResolvedProjectScript) {
						fmt.Fprintf(w, "%s\t%s\t%t\t%t\t%t\t%t\t%s\n",
							s.Name, s.Source, s.Setup, s.Settle, s.Async, s.StopOnSettle, s.Command)
					})
			})
		},
	}
}

func newProjectScriptAddCmd(st *rootState) *cobra.Command {
	var (
		name         string
		command      string
		setup        bool
		settle       bool
		async        bool
		stopOnSettle bool
		replace      bool
	)

	cmd := &cobra.Command{
		Use:   "add <id-or-path>",
		Short: "Add a local lifecycle script override to a project",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				proj, err := a.ResolveProject(ctx, args[0])
				if err != nil {
					return err
				}
				res, err := a.AddProjectScript(ctx, proj.ID, domain.ProjectScript{
					Name:         name,
					Command:      command,
					Setup:        setup,
					Settle:       settle,
					Async:        async,
					StopOnSettle: stopOnSettle,
				}, replace)
				if err != nil {
					return err
				}
				return st.writeResult(cmd, res, "Added script %q to project %s (%s)\n", res.Script.Name, res.Project.Title, res.Project.ID)
			})
		},
	}

	cmd.Flags().StringVar(&name, "name", "", "Script name")
	cmd.Flags().StringVar(&command, "command", "", "Shell command to run")
	cmd.Flags().BoolVar(&setup, "setup", false, "Run during worktree creation")
	cmd.Flags().BoolVar(&settle, "settle", false, "Run during thread settlement")
	cmd.Flags().BoolVar(&async, "async", false, "Start setup script asynchronously without blocking the first turn")
	cmd.Flags().BoolVar(&stopOnSettle, "stop-on-settle", false, "Terminate the script process group when the thread settles")
	cmd.Flags().BoolVar(&replace, "replace", false, "Replace an existing local script with the same name")
	_ = cmd.MarkFlagRequired("name")
	_ = cmd.MarkFlagRequired("command")
	return cmd
}

func newProjectScriptRemoveCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:     "remove <id-or-path> <name>",
		Aliases: []string{"rm", "delete"},
		Short:   "Remove a local lifecycle script from a project",
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				proj, err := a.ResolveProject(ctx, args[0])
				if err != nil {
					return err
				}
				res, err := a.RemoveProjectScript(ctx, proj.ID, args[1])
				if err != nil {
					return err
				}
				return st.writeResult(cmd, res, "Removed script %q from project %s (%s)\n", res.Removed, res.Project.Title, res.Project.ID)
			})
		},
	}
}
