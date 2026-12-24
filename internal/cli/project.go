package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/client"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/forge"
)

func newProjectCmd(st *rootState) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "project",
		Short: "Manage local xocode project workspaces",
	}

	cmd.AddCommand(
		newProjectAddCmd(st),
		newProjectListCmd(st),
		newProjectShowCmd(st),
		newProjectSetCmd(st),
		newProjectTrustCmd(st),
		newProjectScriptCmd(st),
		newProjectRemoveCmd(st),
		newProjectTrackerCmd(st),
	)
	return cmd
}

func newProjectAddCmd(st *rootState) *cobra.Command {
	var title string

	cmd := &cobra.Command{
		Use:   "add <path>",
		Short: "Register a local repository or folder as a xocode project",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				proj, created, err := a.RegisterProject(ctx, args[0], title)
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

	cmd.Flags().StringVar(&title, "title", "", "Optional display title for the project")
	return cmd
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
				return writeList(st, cmd, projects,
					"No projects registered. Run `xocode project add <path>` to add one.",
					"ID\tTITLE\tWORKSPACE",
					func(w io.Writer, p domain.Project) {
						fmt.Fprintf(w, "%s\t%s\t%s\n", p.ID, p.Title, p.WorkspaceRoot)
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
		Short: "Keep a project's issues in Linear or Jira instead of its git host",
	}
	cmd.AddCommand(newProjectTrackerLinearCmd(st), newProjectTrackerJiraCmd(st), newProjectTrackerClearCmd(st))
	return cmd
}

func newProjectTrackerLinearCmd(st *rootState) *cobra.Command {
	var team string
	cmd := &cobra.Command{
		Use:   "linear <id-or-path>",
		Short: "Use a Linear team for the project's issues, reading a personal API key from stdin",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			tracker, err := forge.LinearTracker(team)
			if err != nil {
				return err
			}
			return setProjectTracker(st, cmd, args[0], tracker, "Linear API key")
		},
	}
	cmd.Flags().StringVar(&team, "team", "", "Key of the Linear team, like ENG")
	_ = cmd.MarkFlagRequired("team")
	return cmd
}

func newProjectTrackerJiraCmd(st *rootState) *cobra.Command {
	var site, project, email string
	cmd := &cobra.Command{
		Use:   "jira <id-or-path>",
		Short: "Use a Jira Cloud project for the project's issues, reading an API token from stdin",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			tracker, err := forge.JiraTracker(site, project, email)
			if err != nil {
				return err
			}
			return setProjectTracker(st, cmd, args[0], tracker, "Jira API token")
		},
	}
	cmd.Flags().StringVar(&site, "site", "", "Jira Cloud site, like your-team.atlassian.net")
	cmd.Flags().StringVar(&project, "project", "", "Key of the Jira project, like WEB")
	cmd.Flags().StringVar(&email, "email", "", "Email address of the Atlassian account the API token belongs to")
	for _, name := range []string{"site", "project", "email"} {
		_ = cmd.MarkFlagRequired(name)
	}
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
		return st.writeResult(cmd, map[string]any{"project": updated},
			"Issues for %s now go to %s\n", updated.Title, trackerLabel(tracker))
	})
}

func trackerLabel(t domain.IssueTracker) string {
	if t.Kind == domain.IssueTrackerJira {
		return fmt.Sprintf("Jira project %s on %s", t.Scope, t.Site)
	}
	return "Linear team " + t.Scope
}

func newProjectTrackerClearCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:   "clear <id-or-path>",
		Short: "Send a project's issues back to its git host and delete the stored tracker token",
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
				return st.writeResult(cmd, map[string]any{"project": updated}, "Issues for %s now go to its git host\n", updated.Title)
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

func newProjectShowCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:   "show [id-or-path]",
		Short: "Show effective project settings with source tiers and merged lifecycle scripts",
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
				fmt.Fprintf(out, "Project:       %s (%s)\n", res.Project.Title, res.Project.ID)
				fmt.Fprintf(out, "Workspace:     %s\n", res.Project.WorkspaceRoot)
				fmt.Fprintf(out, "Repo Config:   %s\n", valueOrDash(res.Settings.RepoConfigPath))
				fmt.Fprintf(out, "Repo Scripts:  %s\n", repoTrustStatus(res.Settings))
				fmt.Fprintln(out)
				fmt.Fprintln(out, "Settings:")
				tw := newTabWriter(out)
				fmt.Fprintln(tw, "SETTING\tVALUE\tSOURCE")
				fmt.Fprintf(tw, "default_model\t%s\t%s\n", formatModelSelection(res.Settings.DefaultModelSelection.Value), res.Settings.DefaultModelSelection.Source)
				fmt.Fprintf(tw, "default_use_worktree\t%t\t%s\n", res.Settings.DefaultUseWorktree.Value, res.Settings.DefaultUseWorktree.Source)
				fmt.Fprintf(tw, "default_start_from_origin\t%t\t%s\n", res.Settings.DefaultStartFromOrigin.Value, res.Settings.DefaultStartFromOrigin.Source)
				fmt.Fprintf(tw, "worktree_submodules\t%t\t%s\n", res.Settings.WorktreeSubmodules.Value, res.Settings.WorktreeSubmodules.Source)
				fmt.Fprintf(tw, "worktree_sparse_patterns_path\t%s\t%s\n", valueOrDash(res.Settings.WorktreeSparsePatterns.Value), res.Settings.WorktreeSparsePatterns.Source)
				if err := tw.Flush(); err != nil {
					return err
				}

				fmt.Fprintf(out, "\nScripts (%d):\n", len(res.Settings.Scripts))
				if len(res.Settings.Scripts) == 0 {
					fmt.Fprintln(out, "  None configured.")
					return nil
				}
				stw := newTabWriter(out)
				fmt.Fprintln(stw, "NAME\tSOURCE\tSETUP\tSETTLE\tASYNC\tSTOP-ON-SETTLE\tCOMMAND")
				for _, s := range res.Settings.Scripts {
					fmt.Fprintf(stw, "%s\t%s\t%t\t%t\t%t\t%t\t%s\n",
						s.Name, s.Source, s.Setup, s.Settle, s.Async, s.StopOnSettle, s.Command)
				}
				return stw.Flush()
			})
		},
	}
}

func newProjectSetCmd(st *rootState) *cobra.Command {
	var (
		title                string
		providerID           string
		model                string
		clearModel           bool
		useWorktree          bool
		clearUseWorktree     bool
		startFromOrigin      bool
		clearStartFromOrigin bool
	)

	cmd := &cobra.Command{
		Use:   "set <id-or-path>",
		Short: "Store local per-project setting overrides in SQLite without modifying xocode.toml",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			update := app.ProjectSettingsUpdate{
				ClearModel:           clearModel,
				ClearUseWorktree:     clearUseWorktree,
				ClearStartFromOrigin: clearStartFromOrigin,
			}
			changed := clearModel || clearUseWorktree || clearStartFromOrigin
			if cmd.Flags().Changed("title") {
				update.Title = &title
				changed = true
			}
			if cmd.Flags().Changed("provider") {
				id := domain.ProviderInstanceID(strings.TrimSpace(providerID))
				update.Provider = &id
				changed = true
			}
			if cmd.Flags().Changed("model") {
				update.Model = &model
				changed = true
			}
			if cmd.Flags().Changed("use-worktree") {
				update.UseWorktree = &useWorktree
				changed = true
			}
			if cmd.Flags().Changed("start-from-origin") {
				update.StartFromOrigin = &startFromOrigin
				changed = true
			}
			if !changed {
				return fmt.Errorf("specify at least one setting flag (for example --use-worktree, --start-from-origin, --provider, --model, or --title)")
			}
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				proj, err := a.ResolveProject(ctx, args[0])
				if err != nil {
					return err
				}
				update.ProjectID = proj.ID
				res, err := a.UpdateProjectSettings(ctx, update)
				if err != nil {
					return err
				}
				return st.writeResult(cmd, res, "Updated settings for project %s (%s)\n", res.Project.Title, res.Project.ID)
			})
		},
	}

	cmd.Flags().StringVar(&title, "title", "", "Set display title for the project")
	cmd.Flags().StringVar(&providerID, "provider", "", "Set local default provider instance override")
	cmd.Flags().StringVar(&model, "model", "", "Set local default model override")
	cmd.Flags().BoolVar(&clearModel, "clear-model", false, "Clear local default model selection override")
	cmd.Flags().BoolVar(&useWorktree, "use-worktree", false, "Set local default_use_worktree override")
	cmd.Flags().BoolVar(&clearUseWorktree, "clear-use-worktree", false, "Clear local default_use_worktree override")
	cmd.Flags().BoolVar(&startFromOrigin, "start-from-origin", false, "Set local default_start_from_origin override")
	cmd.Flags().BoolVar(&clearStartFromOrigin, "clear-start-from-origin", false, "Clear local default_start_from_origin override")
	return cmd
}

func newProjectTrustCmd(st *rootState) *cobra.Command {
	var revoke bool

	cmd := &cobra.Command{
		Use:   "trust [id-or-path]",
		Short: "Approve or revoke execution of checked-in xocode.toml lifecycle scripts",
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
					return st.writeResult(cmd, res, "Revoked script trust for project %s (%s)\n", res.Project.Title, res.Project.ID)
				}
				return st.writeResult(cmd, res, "Trusted %d repo script(s) for project %s (%s)\n", res.ScriptCount, res.Project.Title, res.Project.ID)
			})
		},
	}

	cmd.Flags().BoolVar(&revoke, "revoke", false, "Revoke trust for checked-in xocode.toml scripts")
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
		Short: "Add a local lifecycle script to a project in SQLite",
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
