package cli

import (
	"context"
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/client"
	"github.com/tyk-swe/xocode/internal/domain"
)

func newSkillsCmd(st *rootState) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "skills",
		Short: "List, enable, and disable agent skills globally or per project",
	}
	cmd.AddCommand(
		newSkillsListCmd(st),
		newSkillsSetCmd(st, false),
		newSkillsSetCmd(st, true),
	)
	return cmd
}

func newSkillsListCmd(st *rootState) *cobra.Command {
	var projectFlag string
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List discovered skills and their enabled/disabled state",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				projectID, err := resolveOptionalProjectID(ctx, a, projectFlag)
				if err != nil {
					return err
				}
				skills, err := a.ListSkills(ctx, projectID)
				if err != nil {
					return err
				}
				return writeList(st, cmd, skills, "No skills found.", "NAME\tSTATUS\tSOURCE\tPATH", func(w io.Writer, sk domain.SkillStatus) {
					status := "enabled"
					if sk.Disabled {
						status = "disabled"
					}
					source := "global"
					if sk.ProjectOverride != nil {
						source = "project"
					}
					fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", sk.Name, status, source, valueOrDash(sk.Path))
				})
			})
		},
	}
	cmd.Flags().StringVar(&projectFlag, "project", "", "Project ID or workspace path")
	return cmd
}

func newSkillsSetCmd(st *rootState, disable bool) *cobra.Command {
	var projectFlag string
	use := "enable <name>"
	short := "Enable a skill globally or for a project"
	verb := "Enabled"
	if disable {
		use = "disable <name>"
		short = "Disable a skill globally or for a project"
		verb = "Disabled"
	}
	cmd := &cobra.Command{
		Use:   use,
		Short: short,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				projectID, err := resolveOptionalProjectID(ctx, a, projectFlag)
				if err != nil {
					return err
				}
				res, err := a.SetSkillDisabled(ctx, domain.SetSkillDisabledInput{
					ProjectID: projectID,
					Name:      args[0],
					Disabled:  disable,
				})
				if err != nil {
					return err
				}
				return st.writeResult(cmd, res, "%s skill %s\n", verb, res.Name)
			})
		},
	}
	cmd.Flags().StringVar(&projectFlag, "project", "", "Project ID or workspace path")
	return cmd
}
