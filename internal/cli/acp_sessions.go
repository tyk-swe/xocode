package cli

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/client"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/export"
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
		Short: "List native sessions from Claude, Codex, Pi, or ACP providers",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			providerID := domain.ProviderInstanceID(strings.TrimSpace(providerFlag))
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				sessions, err := a.ListNativeSessions(ctx, app.ListNativeSessionsInput{
					ProviderInstanceID: providerID,
					Project:            strings.TrimSpace(projectFlag),
					Cwd:                strings.TrimSpace(cwdFlag),
				})
				if err != nil {
					return err
				}
				emptyMsg := "No native sessions found."
				if providerID != "" {
					emptyMsg = fmt.Sprintf("No native sessions reported by %s.", providerID)
				}
				return writeList(st, cmd, sessions, emptyMsg,
					"PROVIDER\tSESSION ID\tPROJECT\tTITLE\tCWD\tUPDATED",
					func(w io.Writer, s provider.NativeSessionInfo) {
						projectCol := cmp.Or(s.ProjectTitle, s.GitRoot)
						fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n",
							valueOrDash(string(s.ProviderInstanceID)),
							s.SessionID,
							valueOrDash(projectCol),
							valueOrDash(s.Title),
							valueOrDash(s.Cwd),
							valueOrDash(s.UpdatedAt))
					})
			})
		},
	}

	cmd.Flags().StringVar(&providerFlag, "provider", "", "Provider instance ID to query (omit to scan all providers)")
	cmd.Flags().StringVar(&projectFlag, "project", "", "Project ID or path used to filter native sessions")
	cmd.Flags().StringVar(&cwdFlag, "cwd", "", "Working directory filter for native sessions")
	return cmd
}

func newThreadImportCmd(st *rootState) *cobra.Command {
	var (
		fileFlag        string
		fromFlag        string
		forceFlag       bool
		providerFlag    string
		projectFlag     string
		cwdFlag         string
		titleFlag       string
		modelFlag       string
		modeFlag        string
		interactionFlag string
	)

	cmd := &cobra.Command{
		Use:   "import [<native-session-id>]",
		Short: "Import a portable JSON, Claude Code, or OpenCode transcript file, or an existing native Claude, Codex, Pi, or ACP session",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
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
			fallbackProject := ""
			if project == "" && cwd == "" {
				wd, err := os.Getwd()
				if err != nil {
					return fmt.Errorf("determine working directory: %w", err)
				}
				fallbackProject = wd
			}

			fileSource := strings.TrimSpace(fileFlag)
			if fileSource != "" {
				if len(args) > 0 {
					return fmt.Errorf("cannot pass <native-session-id> together with --file")
				}
				sourceFormat, err := export.ParseSourceFormat(fromFlag)
				if err != nil {
					return err
				}
				payload, err := export.LoadSource(cmd.Context(), fileSource, export.LoadOptions{
					Stdin: cmd.InOrStdin(),
				})
				if err != nil {
					return err
				}
				return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
					proj, err := a.ImportPortableSession(ctx, app.ImportPortableSessionInput{
						Project:         cmp.Or(project, cwd, fallbackProject),
						Provider:        domain.ProviderInstanceID(strings.TrimSpace(providerFlag)),
						Model:           strings.TrimSpace(modelFlag),
						Title:           strings.TrimSpace(titleFlag),
						RuntimeMode:     runtimeMode,
						InteractionMode: interactionMode,
						SourceFormat:    sourceFormat,
						Payload:         payload,
						Force:           forceFlag,
						CreationSource:  domain.CreationSourceCLI,
					})
					if err != nil {
						return err
					}
					payloadOut := map[string]any{
						"threadId":        proj.Thread.ID,
						"projectId":       proj.Thread.ProjectID,
						"title":           proj.Thread.Title,
						"provider":        proj.Thread.ProviderInstanceID,
						"runtimeMode":     proj.Thread.RuntimeMode,
						"interactionMode": proj.Thread.InteractionMode,
						"source":          fileSource,
					}
					return st.writeResult(cmd, payloadOut,
						"Imported session into thread %s (%s)\n",
						proj.Thread.ID, proj.Thread.Title)
				})
			}

			if len(args) != 1 {
				return fmt.Errorf("specify either --file <path-or-url> or <native-session-id> --provider <id>")
			}
			nativeID := strings.TrimSpace(args[0])
			providerID := domain.ProviderInstanceID(strings.TrimSpace(providerFlag))
			if nativeID == "" {
				return fmt.Errorf("native session ID is required")
			}
			if providerID == "" {
				return fmt.Errorf("--provider is required")
			}

			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				proj, err := a.ImportNativeSession(ctx, app.ImportNativeSessionInput{
					ProviderInstanceID: providerID,
					NativeSessionID:    nativeID,
					Project:            project,
					FallbackProject:    fallbackProject,
					Cwd:                cwd,
					Title:              strings.TrimSpace(titleFlag),
					Model:              strings.TrimSpace(modelFlag),
					RuntimeMode:        runtimeMode,
					InteractionMode:    interactionMode,
				})
				if err != nil {
					return err
				}
				resolvedNativeID := nativeID
				if proj.Thread.ActiveProviderThreadID != nil {
					for _, pt := range proj.ProviderThreads {
						if pt.ID == *proj.Thread.ActiveProviderThreadID && pt.NativeThreadRef != nil && pt.NativeThreadRef.NativeID != "" {
							resolvedNativeID = pt.NativeThreadRef.NativeID
							break
						}
					}
				}
				payload := map[string]any{
					"threadId":        proj.Thread.ID,
					"projectId":       proj.Thread.ProjectID,
					"title":           proj.Thread.Title,
					"provider":        proj.Thread.ProviderInstanceID,
					"nativeSessionId": resolvedNativeID,
					"messageCount":    len(proj.Messages),
					"runtimeMode":     proj.Thread.RuntimeMode,
					"interactionMode": proj.Thread.InteractionMode,
				}
				return st.writeResult(cmd, payload,
					"Imported native session %s into thread %s (%s, %d messages)\n",
					resolvedNativeID, proj.Thread.ID, proj.Thread.Title, len(proj.Messages))
			})
		},
	}

	cmd.Flags().StringVar(&fileFlag, "file", "", "Local file path, '-' for stdin, or HTTP(S) URL of a session transcript to import")
	cmd.Flags().StringVar(&fromFlag, "from", "auto", "Source transcript format (auto, xocode, claude, or opencode)")
	cmd.Flags().BoolVar(&forceFlag, "force", false, "Import a new thread copy even if this session was already imported into the project")
	cmd.Flags().StringVar(&providerFlag, "provider", "", "Provider instance ID owning the native session (claude, codex, pi, or ACP), or the provider for a --file import")
	cmd.Flags().StringVar(&projectFlag, "project", "", "Target project ID or path (defaults to transcript git root or current directory)")
	cmd.Flags().StringVar(&cwdFlag, "cwd", "", "Working directory of the native session to preserve on resume")
	cmd.Flags().StringVar(&titleFlag, "title", "", "Optional thread title")
	cmd.Flags().StringVar(&modelFlag, "model", "", "Optional model override")
	cmd.Flags().StringVar(&modeFlag, "mode", "", "Runtime permission mode")
	cmd.Flags().StringVar(&interactionFlag, "interaction", "", "Interaction mode (default or plan)")
	return cmd
}
