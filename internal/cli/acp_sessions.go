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
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

func newThreadSessionsCmd(st *rootState) *cobra.Command {
	var (
		providerFlag string
		projectFlag  string
		cwdFlag      string
	)

	cmd := &cobra.Command{
		Use:   "sessions",
		Short: "List native sessions advertised by an ACP provider",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			providerID := domain.ProviderInstanceID(strings.TrimSpace(providerFlag))
			if providerID == "" {
				return fmt.Errorf("--provider is required")
			}
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				sessions, err := a.ListNativeSessions(ctx, app.ListNativeSessionsInput{
					ProviderInstanceID: providerID,
					Project:            strings.TrimSpace(projectFlag),
					Cwd:                strings.TrimSpace(cwdFlag),
				})
				if err != nil {
					return err
				}
				return writeList(st, cmd, sessions, fmt.Sprintf("No native sessions reported by %s.", providerID),
					"SESSION ID\tTITLE\tCWD\tUPDATED",
					func(w io.Writer, s provider.NativeSessionInfo) {
						fmt.Fprintf(w, "%s\t%s\t%s\t%s\n",
							s.SessionID, valueOrDash(s.Title), valueOrDash(s.Cwd), valueOrDash(s.UpdatedAt))
					})
			})
		},
	}

	cmd.Flags().StringVar(&providerFlag, "provider", "", "ACP provider instance ID to query")
	cmd.Flags().StringVar(&projectFlag, "project", "", "Project ID or path used to filter native sessions")
	cmd.Flags().StringVar(&cwdFlag, "cwd", "", "Working directory filter passed to session/list")
	return cmd
}

func newThreadImportCmd(st *rootState) *cobra.Command {
	var (
		providerFlag    string
		projectFlag     string
		cwdFlag         string
		titleFlag       string
		modelFlag       string
		modeFlag        string
		interactionFlag string
	)

	cmd := &cobra.Command{
		Use:   "import <native-session-id>",
		Short: "Import an existing native ACP session into a resumable xocode thread",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			nativeID := strings.TrimSpace(args[0])
			providerID := domain.ProviderInstanceID(strings.TrimSpace(providerFlag))
			if nativeID == "" {
				return fmt.Errorf("native session ID is required")
			}
			if providerID == "" {
				return fmt.Errorf("--provider is required")
			}

			var runtimeMode domain.RuntimeMode
			if strings.TrimSpace(modeFlag) != "" {
				parsed, err := domain.ParseRuntimeMode(modeFlag)
				if err != nil {
					return err
				}
				runtimeMode = parsed
			}
			var interactionMode domain.InteractionMode
			if strings.TrimSpace(interactionFlag) != "" {
				parsed, err := domain.ParseInteractionMode(interactionFlag)
				if err != nil {
					return err
				}
				interactionMode = parsed
			}

			project := strings.TrimSpace(projectFlag)
			cwd := strings.TrimSpace(cwdFlag)
			if project == "" && cwd == "" {
				wd, err := os.Getwd()
				if err != nil {
					return fmt.Errorf("determine working directory: %w", err)
				}
				project = wd
			}

			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				proj, err := a.ImportNativeSession(ctx, app.ImportNativeSessionInput{
					ProviderInstanceID: providerID,
					NativeSessionID:    nativeID,
					Project:            project,
					Cwd:                cwd,
					Title:              strings.TrimSpace(titleFlag),
					Model:              strings.TrimSpace(modelFlag),
					RuntimeMode:        runtimeMode,
					InteractionMode:    interactionMode,
				})
				if err != nil {
					return err
				}
				payload := map[string]any{
					"threadId":        proj.Thread.ID,
					"projectId":       proj.Thread.ProjectID,
					"title":           proj.Thread.Title,
					"provider":        proj.Thread.ProviderInstanceID,
					"nativeSessionId": nativeID,
					"runtimeMode":     proj.Thread.RuntimeMode,
					"interactionMode": proj.Thread.InteractionMode,
				}
				return st.writeResult(cmd, payload,
					"Imported native session %s into thread %s (%s)\n",
					nativeID, proj.Thread.ID, proj.Thread.Title)
			})
		},
	}

	cmd.Flags().StringVar(&providerFlag, "provider", "", "ACP provider instance ID owning the native session")
	cmd.Flags().StringVar(&projectFlag, "project", "", "Target project ID or path (defaults to current directory)")
	cmd.Flags().StringVar(&cwdFlag, "cwd", "", "Working directory of the native session to preserve on resume")
	cmd.Flags().StringVar(&titleFlag, "title", "", "Optional thread title")
	cmd.Flags().StringVar(&modelFlag, "model", "", "Optional model override")
	cmd.Flags().StringVar(&modeFlag, "mode", "", "Runtime permission mode")
	cmd.Flags().StringVar(&interactionFlag, "interaction", "", "Interaction mode (default or plan)")
	return cmd
}
