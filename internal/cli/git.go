package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/client"
	"github.com/tyk-swe/xocode/internal/forge"
)

func newGitCmd(st *rootState) *cobra.Command {
	root := &cobra.Command{
		Use:   "git",
		Short: "Run stacked Git actions and generate commit, branch, and PR copy",
	}
	var flags workspaceFlags
	flags.bind(root)

	root.AddCommand(
		newGitRunCmd(st, &flags),
		newGitCommitMessageCmd(st, &flags),
		newGitBranchNameCmd(st, &flags),
		newGitPRCopyCmd(st, &flags),
	)
	return root
}

func newGitRunCmd(st *rootState, flags *workspaceFlags) *cobra.Command {
	var (
		action         string
		autoBranch     bool
		branch         string
		base           string
		commitMessage  string
		prTitle        string
		prBody         string
		draft          bool
		labels         []string
		allowPushHooks bool
		allowBasePush  bool
	)
	cmd := &cobra.Command{
		Use:   "run [commit|commit_push|commit_push_pr]",
		Short: "Run stacked Git actions (branch, commit, push, and PR)",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				target, err := flags.resolve(ctx, a)
				if err != nil {
					return err
				}
				selectedAction := strings.TrimSpace(action)
				if len(args) > 0 {
					selectedAction = strings.TrimSpace(args[0])
				}
				if selectedAction == "" {
					selectedAction = string(forge.StackedActionCommitPushPR)
				}
				req := forge.StackedGitRequest{
					Target:              target,
					Action:              forge.StackedGitAction(selectedAction),
					AutoBranch:          autoBranch,
					Branch:              branch,
					Base:                base,
					CommitMessage:       commitMessage,
					PRTitle:             prTitle,
					PRBody:              prBody,
					Draft:               draft,
					Labels:              labels,
					AllowPushHooks:      allowPushHooks,
					AllowPushBaseBranch: allowBasePush,
				}
				res, err := a.RunStackedGitAction(ctx, req)
				if err != nil && st.asJSON && (len(res.Phases) > 0 || len(res.UnapprovedHooks) > 0) {
					return errors.Join(err, st.writeJSON(cmd, res))
				}
				if err != nil {
					if len(res.Phases) > 0 || len(res.UnapprovedHooks) > 0 {
						writeStackedGitResult(cmd.OutOrStdout(), res)
					}
					return err
				}
				if st.asJSON {
					return st.writeJSON(cmd, res)
				}
				writeStackedGitResult(cmd.OutOrStdout(), res)
				return nil
			})
		},
	}
	f := cmd.Flags()
	f.StringVar(&action, "action", string(forge.StackedActionCommitPushPR), "Action to run: commit, commit_push, or commit_push_pr")
	f.BoolVar(&autoBranch, "auto-branch", false, "Create a feature branch automatically when on the base branch")
	f.StringVar(&branch, "branch", "", "Explicit branch name to create or switch to")
	f.StringVar(&base, "base", "", "Base branch for the pull request")
	f.StringVarP(&commitMessage, "message", "m", "", "Commit message (generated automatically if omitted)")
	f.StringVar(&prTitle, "title", "", "Pull request title (generated automatically if omitted)")
	f.StringVar(&prBody, "body", "", "Pull request body (generated automatically if omitted)")
	f.BoolVar(&draft, "draft", false, "Open the pull request as a draft")
	f.StringSliceVar(&labels, "label", nil, "Labels to add to the pull request")
	f.BoolVar(&allowPushHooks, "allow-push-hooks", false, "Allow running detected local Git push hooks")
	f.BoolVar(&allowBasePush, "allow-base-push", false, "Allow pushing directly to the protected base branch")
	return cmd
}

func writeStackedGitResult(out io.Writer, res forge.StackedGitResult) {
	for _, phase := range res.Phases {
		if phase.Detail != "" {
			fmt.Fprintf(out, "[%s] %s: %s\n", phase.Phase, phase.Status, phase.Detail)
		} else {
			fmt.Fprintf(out, "[%s] %s\n", phase.Phase, phase.Status)
		}
	}
	if res.PRURL != "" {
		fmt.Fprintf(out, "PR: %s\n", res.PRURL)
	}
	if len(res.UnapprovedHooks) > 0 {
		fmt.Fprintln(out, "Unapproved push hooks detected:")
		for _, hook := range res.UnapprovedHooks {
			fmt.Fprintf(out, "  - %s\n", hook.Describe())
		}
		fmt.Fprintf(out, "Re-run with --allow-push-hooks to approve and continue (%s).\n", cmp.Or(res.Branch, "current branch"))
	}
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
				if !st.asJSON && strings.TrimSpace(res.FallbackNotice) != "" {
					fmt.Fprintf(cmd.ErrOrStderr(), "Warning: %s\n", res.FallbackNotice)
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
				if !st.asJSON && strings.TrimSpace(res.FallbackNotice) != "" {
					fmt.Fprintf(cmd.ErrOrStderr(), "Warning: %s\n", res.FallbackNotice)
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
				if strings.TrimSpace(res.FallbackNotice) != "" {
					fmt.Fprintf(cmd.ErrOrStderr(), "Warning: %s\n", res.FallbackNotice)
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
