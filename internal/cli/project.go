package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/domain"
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
