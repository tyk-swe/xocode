package cli

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/client"
)

func newGitCmd(st *rootState) *cobra.Command {
	root := &cobra.Command{
		Use:   "git",
		Short: "Generate Git commit messages, branch names, and PR copy",
	}
	var flags workspaceFlags
	flags.bind(root)

	root.AddCommand(
		newGitCommitMessageCmd(st, &flags),
		newGitBranchNameCmd(st, &flags),
		newGitPRCopyCmd(st, &flags),
	)
	return root
}

func newGitCommitMessageCmd(st *rootState, flags *workspaceFlags) *cobra.Command {
	var stagedOnly bool
	cmd := &cobra.Command{
		Use:     "commit-message",
		Aliases: []string{"commit-msg", "commit"},
		Short:   "Generate a commit message from local Git changes",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				target, err := flags.resolve(ctx, a)
				if err != nil {
					return err
				}
				res, err := a.GenerateCopy(ctx, app.CopyRequest{
					Target:     target,
					Kind:       app.CopyKindCommit,
					StagedOnly: stagedOnly,
				})
				if err != nil {
					return err
				}
				return st.writeResult(cmd, res, "%s\n", res.Text)
			})
		},
	}
	cmd.Flags().BoolVar(&stagedOnly, "staged", false, "Use only staged changes")
	return cmd
}

func newGitBranchNameCmd(st *rootState, flags *workspaceFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "branch-name [description]",
		Aliases: []string{"branch"},
		Short:   "Generate a branch name from local Git changes or a description",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				target, err := flags.resolve(ctx, a)
				if err != nil {
					return err
				}
				var contextText string
				if len(args) > 0 {
					contextText = strings.TrimSpace(args[0])
				}
				res, err := a.GenerateCopy(ctx, app.CopyRequest{
					Target:  target,
					Kind:    app.CopyKindBranch,
					Context: contextText,
				})
				if err != nil {
					return err
				}
				return st.writeResult(cmd, res, "%s\n", res.Text)
			})
		},
	}
	return cmd
}

func newGitPRCopyCmd(st *rootState, flags *workspaceFlags) *cobra.Command {
	var base, head string
	cmd := &cobra.Command{
		Use:   "pr-copy",
		Short: "Generate a pull request title and description from local diffs",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				target, err := flags.resolve(ctx, a)
				if err != nil {
					return err
				}
				res, err := a.GenerateCopy(ctx, app.CopyRequest{
					Target: target,
					Kind:   app.CopyKindPR,
					Base:   base,
					Head:   head,
				})
				if err != nil {
					return err
				}
				if st.asJSON {
					return st.writeJSON(cmd, res)
				}
				fmt.Fprintln(cmd.OutOrStdout(), res.Title)
				if res.Body != "" {
					fmt.Fprintf(cmd.OutOrStdout(), "\n%s\n", res.Body)
				}
				return nil
			})
		},
	}
	cmd.Flags().StringVar(&base, "base", "", "Target base branch for diff")
	cmd.Flags().StringVar(&head, "head", "", "Source head branch or ref for diff")
	return cmd
}
