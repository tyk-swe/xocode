package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/app"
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
			return st.withWriter(cmd, func(ctx context.Context, a *app.App) error {
				proj, created, err := a.EnsureProject(ctx, args[0])
				if err = errors.Join(err, a.Drain(ctx)); err != nil {
					return err
				}
				if trimmed := strings.TrimSpace(title); trimmed != "" && proj.Title != trimmed {
					proj.Title = trimmed
					if err := a.Store().Projects().Upsert(ctx, proj); err != nil {
						return err
					}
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
			return st.withReader(cmd, func(ctx context.Context, a *app.App) error {
				projects, err := a.Engine().ListProjects(ctx)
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
			return st.withWriter(cmd, func(ctx context.Context, a *app.App) error {
				proj, err := a.ResolveProject(ctx, args[0])
				if err != nil {
					return err
				}
				if err := errors.Join(a.Engine().RemoveProject(ctx, proj.ID), a.Drain(ctx)); err != nil {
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
	return st.withWriter(cmd, func(ctx context.Context, a *app.App) error {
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
			return st.withWriter(cmd, func(ctx context.Context, a *app.App) error {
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
