package cli

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/orchestrator"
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
			ctx := cmd.Context()
			a, err := st.openApp(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = a.Close(context.Background()) }()

			proj, created, err := a.EnsureProject(ctx, args[0])
			if err != nil {
				return err
			}
			if strings.TrimSpace(title) != "" && proj.Title != strings.TrimSpace(title) {
				proj.Title = strings.TrimSpace(title)
				if err := a.Store().Projects().Upsert(ctx, proj); err != nil {
					return err
				}
			}

			if st.asJSON {
				return st.writeJSON(cmd, map[string]any{
					"project": proj,
					"created": created,
				})
			}

			action := "Added"
			if !created {
				action = "Existing"
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s project %s (%s) at %s\n", action, proj.Title, proj.ID, proj.WorkspaceRoot)
			return nil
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
			ctx := cmd.Context()
			a, err := st.openReader(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = a.Close(context.Background()) }()

			projects, err := a.Engine().ListProjects(ctx)
			if err != nil {
				return err
			}
			if projects == nil {
				projects = []domain.Project{}
			}
			if st.asJSON {
				return st.writeJSON(cmd, projects)
			}
			if len(projects) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "No projects registered. Run `xocode project add <path>` to add one.")
				return nil
			}

			tw := newTabWriter(cmd.OutOrStdout())
			fmt.Fprintln(tw, "ID\tTITLE\tWORKSPACE")
			for _, p := range projects {
				fmt.Fprintf(tw, "%s\t%s\t%s\n", p.ID, p.Title, p.WorkspaceRoot)
			}
			return tw.Flush()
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
			ctx := cmd.Context()
			a, err := st.openApp(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = a.Close(context.Background()) }()

			proj, err := a.ResolveProject(ctx, args[0])
			if err != nil {
				// Also try raw cleaned abs path in case the directory was already deleted on disk.
				if abs, aerr := filepath.Abs(args[0]); aerr == nil {
					if found, ok, ferr := a.Store().Projects().FindActiveByWorkspaceRoot(ctx, filepath.Clean(abs)); ferr == nil && ok {
						proj = found
						err = nil
					}
				}
				if err != nil {
					return err
				}
			}

			if err := a.Engine().RemoveProject(ctx, proj.ID); err != nil {
				return err
			}
			if st.asJSON {
				return st.writeJSON(cmd, map[string]any{
					"removed": true,
					"project": proj,
				})
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Removed project %s (%s)\n", proj.Title, proj.ID)
			return nil
		},
	}
}

// Keep orchestrator import referenced cleanly if future project helpers expand.
var _ = orchestrator.ErrProjectNotFound
