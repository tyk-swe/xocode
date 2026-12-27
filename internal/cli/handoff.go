package cli

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/client"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
)

func newThreadHandoffCmd(st *rootState) *cobra.Command {
	var (
		projectFlag  string
		worktreeFlag bool
		branchFlag   string
	)
	cmd := &cobra.Command{
		Use:               "handoff <thread-id> <peer-env>",
		Short:             "Hand off an idle thread and its local Git state to a linked peer environment",
		Args:              cobra.ExactArgs(2),
		ValidArgsFunction: st.completeThreadHandoffArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			threadID := domain.ThreadID(strings.TrimSpace(args[0]))
			peerName := strings.TrimSpace(args[1])
			if threadID == "" || peerName == "" {
				return fmt.Errorf("thread ID and peer environment name are required")
			}

			var (
				bundle app.ThreadHandoffBundle
				remote *client.Client
				closeR func()
			)
			if err := st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				var exportErr error
				bundle, exportErr = a.ExportThreadHandoff(ctx, threadID)
				if exportErr != nil {
					return exportErr
				}
				if proxied, proxyErr := a.DialPeerProxy(ctx, peerName); proxyErr == nil {
					remote = proxied
					closeR = proxied.Close
				}
				return nil
			}); err != nil {
				return err
			}
			if remote == nil {
				home, err := st.home()
				if err != nil {
					return err
				}
				cfg, err := config.LoadFromDir(home)
				if err != nil {
					return err
				}
				peer, ok := cfg.Peers[peerName]
				if !ok {
					return fmt.Errorf("linked environment %q not found (link one with `xocode environment link %s --url ... --token ...`)", peerName, peerName)
				}
				dialed, err := client.DialRemote(cmd.Context(), peer)
				if err != nil {
					return fmt.Errorf("connect to peer %q: %w", peerName, err)
				}
				remote = dialed
				closeR = dialed.Close
			}
			defer closeR()

			imported, err := remote.ImportThreadHandoff(cmd.Context(), app.ImportThreadHandoffInput{
				Bundle:      bundle,
				Project:     strings.TrimSpace(projectFlag),
				UseWorktree: worktreeFlag,
				Branch:      strings.TrimSpace(branchFlag),
			})
			if err != nil {
				return fmt.Errorf("import thread on peer %q: %w", peerName, err)
			}

			payload := map[string]any{
				"sourceThreadId":      threadID,
				"peer":                peerName,
				"targetThreadId":      imported.Thread.ID,
				"targetProjectId":     imported.Thread.ProjectID,
				"branch":              imported.Thread.Branch,
				"unpushedCommitCount": bundle.UnpushedCommitCount,
				"untrackedFileCount":  len(bundle.UntrackedFiles),
				"hasUncommittedPatch": bundle.UncommittedPatch != "",
			}
			if st.asJSON {
				return st.writeJSON(cmd, payload)
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "Handed off thread %s to %s\n", threadID, peerName)
			fmt.Fprintf(out, "Target Thread ID: %s\n", imported.Thread.ID)
			fmt.Fprintf(out, "Target Project:   %s\n", imported.Thread.ProjectID)
			if imported.Thread.Branch != "" {
				fmt.Fprintf(out, "Branch:           %s\n", imported.Thread.Branch)
			}
			if bundle.UnpushedCommitCount > 0 || bundle.UncommittedPatch != "" || len(bundle.UntrackedFiles) > 0 {
				fmt.Fprintf(out, "Git State:        %d unpushed commits, patch=%t, %d untracked files\n",
					bundle.UnpushedCommitCount, bundle.UncommittedPatch != "", len(bundle.UntrackedFiles))
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&projectFlag, "project", "", "Target project title or ID on the peer environment")
	cmd.Flags().BoolVar(&worktreeFlag, "worktree", false, "Create a dedicated Git worktree on the peer environment")
	cmd.Flags().StringVar(&branchFlag, "branch", "", "Target branch name on the peer environment")
	return cmd
}
