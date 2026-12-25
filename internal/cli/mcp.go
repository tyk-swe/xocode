package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/client"
	"github.com/tyk-swe/xocode/internal/domain"
)

type unclosedWriter struct{ io.Writer }

func (unclosedWriter) Close() error { return nil }

func newMCPBridgeCmd() *cobra.Command {
	return &cobra.Command{
		Use:    app.MCPBridgeCommand,
		Short:  "Connect a coding agent to the running xocode process over stdio",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return app.BridgeAgentTools(cmd.Context(), os.Getenv,
				io.NopCloser(cmd.InOrStdin()), unclosedWriter{cmd.OutOrStdout()})
		},
	}
}

func newACPMCPCallCmd() *cobra.Command {
	return &cobra.Command{
		Use:    app.ACPMCPCallCommand + " <tool> <arguments-json>",
		Short:  "Call one xocode MCP tool from an ACP agent terminal",
		Hidden: true,
		Args:   cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			rawArgs := args[1]
			if rawArgs == "-" {
				data, err := io.ReadAll(cmd.InOrStdin())
				if err != nil {
					return err
				}
				rawArgs = string(data)
			}
			out, err := app.CallAgentTool(cmd.Context(), os.Getenv, args[0], rawArgs)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), out)
			return err
		},
	}
}

func newMCPCmd(st *rootState) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Manage user MCP servers, external MCP endpoint, and bearer tokens",
	}
	cmd.AddCommand(
		newMCPServersCmd(st),
		newMCPURLCmd(st),
		newMCPTokenCmd(st),
	)
	return cmd
}

func newMCPURLCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:   "url",
		Short: "Print the external MCP endpoint URL",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				endpoint, err := a.ExternalMCPURL(ctx)
				if err != nil {
					return err
				}
				if strings.TrimSpace(endpoint) == "" {
					if st.asJSON {
						return st.writeJSON(cmd, map[string]any{"enabled": false, "url": ""})
					}
					return fmt.Errorf("external MCP listener is not enabled (configure mcp.bind_address and mcp.port in config.toml and restart the server)")
				}
				return st.writeResult(cmd, map[string]any{"enabled": true, "url": endpoint}, "%s\n", endpoint)
			})
		},
	}
}

func newMCPTokenCmd(st *rootState) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "token",
		Short: "Create, list, and revoke external MCP bearer tokens",
	}
	cmd.AddCommand(
		newMCPTokenCreateCmd(st),
		newMCPTokenListCmd(st),
		newMCPTokenRevokeCmd(st),
	)
	return cmd
}

func newMCPTokenCreateCmd(st *rootState) *cobra.Command {
	var (
		scopeFlag string
		labelFlag string
		daysFlag  int
	)
	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create a new scoped external MCP bearer token",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			scope, err := domain.ParseExternalMCPScope(scopeFlag)
			if err != nil {
				return err
			}
			if daysFlag <= 0 {
				return fmt.Errorf("--days must be positive")
			}
			ttl := time.Duration(daysFlag) * 24 * time.Hour
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				res, err := a.CreateExternalMCPToken(ctx, labelFlag, scope, ttl)
				if err != nil {
					return err
				}
				if st.asJSON {
					return st.writeJSON(cmd, res)
				}
				out := cmd.OutOrStdout()
				fmt.Fprintf(out, "ID:         %s\n", res.Token.ID)
				fmt.Fprintf(out, "Scope:      %s\n", res.Token.Scope)
				if res.Token.Label != "" {
					fmt.Fprintf(out, "Label:      %s\n", res.Token.Label)
				}
				fmt.Fprintf(out, "Expires At: %s\n", res.Token.ExpiresAt.UTC().Format(time.RFC3339))
				fmt.Fprintf(out, "Token:      %s\n", res.Secret)
				return nil
			})
		},
	}
	cmd.Flags().StringVar(&scopeFlag, "scope", string(domain.ExternalMCPScopeReadOnly), "Permission ceiling: read-only, workspace-write, or full-access")
	cmd.Flags().StringVar(&labelFlag, "label", "", "Optional label describing the external client")
	cmd.Flags().IntVar(&daysFlag, "days", 30, "Token lifetime in days")
	return cmd
}

func newMCPTokenListCmd(st *rootState) *cobra.Command {
	var allFlag bool
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List external MCP bearer tokens",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				tokens, err := a.ListExternalMCPTokens(ctx, allFlag)
				if err != nil {
					return err
				}
				now := time.Now().UTC()
				return writeList(st, cmd, tokens, "No external MCP tokens found.", "ID\tSCOPE\tLABEL\tSTATUS\tEXPIRES AT\tLAST USED", func(w io.Writer, tok domain.ExternalMCPToken) {
					status := "active"
					if tok.RevokedAt != nil {
						status = "revoked"
					} else if !tok.ExpiresAt.After(now) {
						status = "expired"
					}
					lastUsed := "-"
					if tok.LastUsedAt != nil {
						lastUsed = tok.LastUsedAt.UTC().Format(time.RFC3339)
					}
					fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n",
						tok.ID,
						tok.Scope,
						valueOrDash(tok.Label),
						status,
						tok.ExpiresAt.UTC().Format(time.RFC3339),
						lastUsed,
					)
				})
			})
		},
	}
	cmd.Flags().BoolVar(&allFlag, "all", false, "Include revoked tokens")
	return cmd
}

func newMCPTokenRevokeCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:   "revoke <token-id>",
		Short: "Revoke an external MCP bearer token immediately",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := domain.ExternalMCPTokenID(strings.TrimSpace(args[0]))
			if id == "" {
				return fmt.Errorf("token id is required")
			}
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				revoked, err := a.RevokeExternalMCPToken(ctx, id)
				if err != nil {
					return err
				}
				if !revoked {
					return fmt.Errorf("token %s was not found or is already revoked", id)
				}
				return st.writeResult(cmd, map[string]any{"id": id, "revoked": true}, "Revoked token %s\n", id)
			})
		},
	}
}

func newMCPServersCmd(st *rootState) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "servers",
		Short: "Manage user MCP servers (stdio and HTTP/OAuth)",
	}
	cmd.AddCommand(
		newMCPServersListCmd(st),
		newMCPServersAddCmd(st),
		newMCPServersEditCmd(st),
		newMCPServersToggleCmd(st),
		newMCPServersRemoveCmd(st),
		newMCPServersLoginCmd(st),
		newMCPServersLogoutCmd(st),
		newMCPServersImportCmd(st),
	)
	return cmd
}

func parseKVFlags(items []string, flagName string) (map[string]string, error) {
	if len(items) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(items))
	for _, raw := range items {
		k, v, ok := strings.Cut(raw, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			return nil, fmt.Errorf("invalid %s entry %q (expected KEY=VALUE)", flagName, raw)
		}
		out[k] = v
	}
	return out, nil
}

func newMCPServersListCmd(st *rootState) *cobra.Command {
	var projectFlag string
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List configured MCP servers",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				projectID, err := resolveOptionalProjectID(ctx, a, projectFlag)
				if err != nil {
					return err
				}
				servers, err := a.ListMCPServers(ctx, projectID)
				if err != nil {
					return err
				}
				return writeList(st, cmd, servers, "No MCP servers configured.", "NAME\tSCOPE\tTYPE\tENABLED\tSTARTUP\tOAUTH\tENDPOINT", func(w io.Writer, s domain.MCPServerSummary) {
					startup := "lazy"
					if s.StartEager {
						startup = "eager"
					}
					endpoint := s.URL
					if s.Type == "stdio" {
						endpoint = s.Command
						if len(s.Args) > 0 {
							endpoint += " " + strings.Join(s.Args, " ")
						}
					}
					oauth := string(s.OAuth.State)
					if oauth == "" {
						oauth = string(domain.MCPOAuthStateNone)
					}
					fmt.Fprintf(w, "%s\t%s\t%s\t%t\t%s\t%s\t%s\n",
						s.Name, s.Scope, s.Type, s.Enabled, startup, oauth, valueOrDash(endpoint))
				})
			})
		},
	}
	cmd.Flags().StringVar(&projectFlag, "project", "", "Project ID or workspace path")
	return cmd
}

func newMCPServersUpsertCmd(st *rootState, edit bool) *cobra.Command {
	var (
		projectFlag       string
		commandFlag       string
		argsFlag          []string
		envFlag           []string
		secretEnvFlag     []string
		urlFlag           string
		headersFlag       []string
		secretHeadersFlag []string
		oauthFlag         bool
		oauthClientID     string
		oauthClientSecret string
		eagerFlag         bool
		disabledFlag      bool
	)
	use := "add <name>"
	short := "Add a new MCP server"
	if edit {
		use = "edit <name>"
		short = "Edit an existing MCP server"
	}
	cmd := &cobra.Command{
		Use:   use,
		Short: short,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			envMap, err := parseKVFlags(envFlag, "--env")
			if err != nil {
				return err
			}
			secretEnvMap, err := parseKVFlags(secretEnvFlag, "--secret-env")
			if err != nil {
				return err
			}
			headersMap, err := parseKVFlags(headersFlag, "--header")
			if err != nil {
				return err
			}
			secretHeadersMap, err := parseKVFlags(secretHeadersFlag, "--secret-header")
			if err != nil {
				return err
			}
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				projectID, err := resolveOptionalProjectID(ctx, a, projectFlag)
				if err != nil {
					return err
				}
				in := domain.MCPServerUpsertInput{
					ProjectID:     projectID,
					Name:          args[0],
					Edit:          edit,
					Command:       commandFlag,
					Args:          argsFlag,
					ArgsSet:       cmd.Flags().Changed("arg"),
					Env:           envMap,
					SecretEnv:     secretEnvMap,
					URL:           urlFlag,
					Headers:       headersMap,
					SecretHeaders: secretHeadersMap,
				}
				if cmd.Flags().Changed("disabled") {
					enabled := !disabledFlag
					in.Enabled = &enabled
				}
				if cmd.Flags().Changed("eager") {
					eager := eagerFlag
					in.StartEager = &eager
				}
				if cmd.Flags().Changed("oauth") {
					v := oauthFlag
					in.OAuthEnabled = &v
				}
				if cmd.Flags().Changed("oauth-client-id") {
					v := oauthClientID
					in.OAuthClientID = &v
				}
				if cmd.Flags().Changed("oauth-client-secret") {
					v := oauthClientSecret
					in.OAuthClientSecret = &v
				}
				res, err := a.UpsertMCPServer(ctx, in)
				if err != nil {
					return err
				}
				verb := "Added"
				if edit {
					verb = "Updated"
				}
				return st.writeResult(cmd, res, "%s MCP server %s (%s)\n", verb, res.Name, res.Type)
			})
		},
	}
	cmd.Flags().StringVar(&projectFlag, "project", "", "Project ID or workspace path")
	cmd.Flags().StringVar(&commandFlag, "command", "", "Command for a stdio MCP server")
	cmd.Flags().StringArrayVar(&argsFlag, "arg", nil, "Argument for a stdio MCP server (repeatable)")
	cmd.Flags().StringArrayVar(&envFlag, "env", nil, "Environment variable KEY=VALUE (repeatable)")
	cmd.Flags().StringArrayVar(&secretEnvFlag, "secret-env", nil, "Secret environment variable KEY=VALUE stored in secrets store (repeatable)")
	cmd.Flags().StringVar(&urlFlag, "url", "", "HTTP(S) endpoint URL for a remote MCP server")
	cmd.Flags().StringArrayVar(&headersFlag, "header", nil, "HTTP header KEY=VALUE (repeatable)")
	cmd.Flags().StringArrayVar(&secretHeadersFlag, "secret-header", nil, "Secret HTTP header KEY=VALUE stored in secrets store (repeatable)")
	cmd.Flags().BoolVar(&oauthFlag, "oauth", false, "Enable OAuth 2.1 authentication for an HTTP server")
	cmd.Flags().StringVar(&oauthClientID, "oauth-client-id", "", "Optional static OAuth client ID")
	cmd.Flags().StringVar(&oauthClientSecret, "oauth-client-secret", "", "Optional static OAuth client secret (stored in secrets store)")
	cmd.Flags().BoolVar(&eagerFlag, "eager", false, "Start stdio server eagerly on session start")
	cmd.Flags().BoolVar(&disabledFlag, "disabled", false, "Create or update the server in disabled state")
	return cmd
}

func newMCPServersAddCmd(st *rootState) *cobra.Command  { return newMCPServersUpsertCmd(st, false) }
func newMCPServersEditCmd(st *rootState) *cobra.Command { return newMCPServersUpsertCmd(st, true) }

func newMCPServersToggleCmd(st *rootState) *cobra.Command {
	var (
		projectFlag string
		enableFlag  bool
		disableFlag bool
		eagerFlag   bool
		lazyFlag    bool
	)
	cmd := &cobra.Command{
		Use:   "toggle <name>",
		Short: "Toggle an MCP server's enabled or eager-start state",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if enableFlag && disableFlag {
				return fmt.Errorf("specify at most one of --enable or --disable")
			}
			if eagerFlag && lazyFlag {
				return fmt.Errorf("specify at most one of --eager or --lazy")
			}
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				projectID, err := resolveOptionalProjectID(ctx, a, projectFlag)
				if err != nil {
					return err
				}
				in := domain.MCPServerToggleInput{
					ProjectID: projectID,
					Name:      args[0],
				}
				if enableFlag {
					v := true
					in.Enabled = &v
				} else if disableFlag {
					v := false
					in.Enabled = &v
				}
				if eagerFlag {
					v := true
					in.StartEager = &v
				} else if lazyFlag {
					v := false
					in.StartEager = &v
				}
				res, err := a.ToggleMCPServer(ctx, in)
				if err != nil {
					return err
				}
				startup := "lazy"
				if res.StartEager {
					startup = "eager"
				}
				return st.writeResult(cmd, res, "MCP server %s: enabled=%t startup=%s\n", res.Name, res.Enabled, startup)
			})
		},
	}
	cmd.Flags().StringVar(&projectFlag, "project", "", "Project ID or workspace path")
	cmd.Flags().BoolVar(&enableFlag, "enable", false, "Enable the server")
	cmd.Flags().BoolVar(&disableFlag, "disable", false, "Disable the server")
	cmd.Flags().BoolVar(&eagerFlag, "eager", false, "Start stdio server eagerly on session start")
	cmd.Flags().BoolVar(&lazyFlag, "lazy", false, "Start stdio server lazily on first tool call")
	return cmd
}

func newMCPServersRemoveCmd(st *rootState) *cobra.Command {
	var projectFlag string
	cmd := &cobra.Command{
		Use:   "remove <name>",
		Short: "Remove an MCP server or project override",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				projectID, err := resolveOptionalProjectID(ctx, a, projectFlag)
				if err != nil {
					return err
				}
				removed, err := a.RemoveMCPServer(ctx, domain.MCPServerRemoveInput{
					ProjectID: projectID,
					Name:      args[0],
				})
				if err != nil {
					return err
				}
				if !removed {
					return fmt.Errorf("MCP server %q not found", args[0])
				}
				return st.writeResult(cmd, map[string]any{"name": args[0], "removed": true}, "Removed MCP server %s\n", args[0])
			})
		},
	}
	cmd.Flags().StringVar(&projectFlag, "project", "", "Project ID or workspace path")
	return cmd
}

func newMCPServersLoginCmd(st *rootState) *cobra.Command {
	var (
		projectFlag   string
		noBrowserFlag bool
	)
	cmd := &cobra.Command{
		Use:   "login <name>",
		Short: "Sign in to an OAuth-protected HTTP MCP server",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				projectID, err := resolveOptionalProjectID(ctx, a, projectFlag)
				if err != nil {
					return err
				}
				res, err := a.MCPOAuthLogin(ctx, domain.MCPOAuthLoginInput{
					ProjectID: projectID,
					Name:      args[0],
					NoBrowser: noBrowserFlag,
					Wait:      !noBrowserFlag,
				})
				if err != nil {
					return err
				}
				if st.asJSON {
					return st.writeJSON(cmd, res)
				}
				if res.Completed {
					fmt.Fprintf(cmd.OutOrStdout(), "Signed in to MCP server %s (state: %s)\n", res.Name, res.Status.State)
					return nil
				}
				fmt.Fprintf(cmd.OutOrStdout(), "Open this URL to sign in to %s:\n%s\n", res.Name, res.AuthURL)
				return nil
			})
		},
	}
	cmd.Flags().StringVar(&projectFlag, "project", "", "Project ID or workspace path")
	cmd.Flags().BoolVar(&noBrowserFlag, "no-browser", false, "Print the authorization URL instead of opening a browser")
	return cmd
}

func newMCPServersLogoutCmd(st *rootState) *cobra.Command {
	var projectFlag string
	cmd := &cobra.Command{
		Use:   "logout <name>",
		Short: "Clear stored OAuth credentials for an MCP server",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				projectID, err := resolveOptionalProjectID(ctx, a, projectFlag)
				if err != nil {
					return err
				}
				res, err := a.MCPOAuthLogout(ctx, domain.MCPOAuthLogoutInput{
					ProjectID: projectID,
					Name:      args[0],
				})
				if err != nil {
					return err
				}
				return st.writeResult(cmd, res, "Signed out of MCP server %s\n", res.Name)
			})
		},
	}
	cmd.Flags().StringVar(&projectFlag, "project", "", "Project ID or workspace path")
	return cmd
}

func newMCPServersImportCmd(st *rootState) *cobra.Command {
	var (
		projectFlag string
		sourceFlag  string
		serversFlag []string
		allFlag     bool
		listOnly    bool
	)
	cmd := &cobra.Command{
		Use:   "import",
		Short: "Discover and import MCP servers from Claude (.claude.json) and Codex (.codex/config.toml)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				projectID, err := resolveOptionalProjectID(ctx, a, projectFlag)
				if err != nil {
					return err
				}
				if listOnly {
					items, err := a.DiscoverExternalMCPServers(ctx, projectID)
					if err != nil {
						return err
					}
					return writeList(st, cmd, items, "No external MCP servers discovered.", "SOURCE\tNAME\tTYPE\tEXISTS\tPATH", func(w io.Writer, d domain.DiscoveredMCPServer) {
						fmt.Fprintf(w, "%s\t%s\t%s\t%t\t%s\n", d.Source, d.Name, d.Transport.Type, d.AlreadyExists, d.SourcePath)
					})
				}
				var selections []domain.MCPImportSelection
				for _, s := range serversFlag {
					selections = append(selections, domain.MCPImportSelection{
						Source:  sourceFlag,
						RawName: s,
					})
				}
				res, err := a.ImportExternalMCPServers(ctx, domain.ImportExternalMCPInput{
					ProjectID:  projectID,
					Selections: selections,
					Source:     sourceFlag,
					All:        allFlag,
				})
				if err != nil {
					return err
				}
				if st.asJSON {
					return st.writeJSON(cmd, res)
				}
				if len(res.Imported) == 0 {
					fmt.Fprintln(cmd.OutOrStdout(), "No MCP servers imported.")
				} else {
					for _, s := range res.Imported {
						fmt.Fprintf(cmd.OutOrStdout(), "Imported %s (%s)\n", s.Name, s.Type)
					}
				}
				for _, skip := range res.Skipped {
					fmt.Fprintf(cmd.ErrOrStderr(), "Skipped %s\n", skip)
				}
				return nil
			})
		},
	}
	cmd.Flags().StringVar(&projectFlag, "project", "", "Project ID or workspace path")
	cmd.Flags().StringVar(&sourceFlag, "source", "all", "Config source to import from: claude, codex, or all")
	cmd.Flags().StringArrayVar(&serversFlag, "server", nil, "Specific server name to import (repeatable)")
	cmd.Flags().BoolVar(&allFlag, "all", false, "Overwrite existing MCP servers with the same name")
	cmd.Flags().BoolVar(&listOnly, "dry-run", false, "List discovered servers without importing")
	return cmd
}
