package cli

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/browser"
	"github.com/tyk-swe/xocode/internal/client"
	"github.com/tyk-swe/xocode/internal/domain"
)

type mcpScopeFlags struct {
	project string
	thread  string
}

func (f *mcpScopeFlags) bind(cmd *cobra.Command, allowThread bool) {
	cmd.Flags().StringVar(&f.project, "project", "", "Target project ID or path (defaults to global scope)")
	if allowThread {
		cmd.Flags().StringVar(&f.thread, "thread", "", "Target thread ID (overrides project/global scope)")
	}
}

func (f mcpScopeFlags) resolve(ctx context.Context, a *client.Client) (domain.MCPServerTarget, error) {
	var target domain.MCPServerTarget
	if strings.TrimSpace(f.project) != "" {
		proj, err := resolveProjectForFlag(ctx, a, f.project, false)
		if err != nil {
			return target, err
		}
		target.ProjectID = proj.ID
	}
	if strings.TrimSpace(f.thread) != "" {
		tid, err := resolveThreadID(ctx, a, f.thread)
		if err != nil {
			return target, err
		}
		target.ThreadID = tid
	}
	return target, nil
}

func parseKVFlag(raw string) (string, string, error) {
	k, v, ok := strings.Cut(raw, "=")
	k = strings.TrimSpace(k)
	if !ok || k == "" {
		return "", "", fmt.Errorf("invalid KEY=VALUE argument %q", raw)
	}
	return k, v, nil
}

func buildMCPVars(plain, secrets, secretRefs, prefixes []string, defaultAuthPrefix bool) ([]domain.MCPServerVariable, error) {
	prefixMap := make(map[string]string, len(prefixes))
	for _, raw := range prefixes {
		k, v, err := parseKVFlag(raw)
		if err != nil {
			return nil, err
		}
		prefixMap[k] = v
	}

	var out []domain.MCPServerVariable
	for _, raw := range plain {
		k, v, err := parseKVFlag(raw)
		if err != nil {
			return nil, err
		}
		out = append(out, domain.MCPServerVariable{
			Name:   k,
			Value:  v,
			Prefix: prefixMap[k],
		})
	}
	for _, raw := range secrets {
		k, v, err := parseKVFlag(raw)
		if err != nil {
			return nil, err
		}
		prefix := prefixMap[k]
		if defaultAuthPrefix && prefix == "" && strings.EqualFold(k, "Authorization") {
			prefix = "Bearer "
		}
		out = append(out, domain.MCPServerVariable{
			Name:      k,
			Value:     v,
			Sensitive: true,
			Prefix:    prefix,
		})
	}
	for _, raw := range secretRefs {
		k, ref, err := parseKVFlag(raw)
		if err != nil {
			return nil, err
		}
		prefix := prefixMap[k]
		if defaultAuthPrefix && prefix == "" && strings.EqualFold(k, "Authorization") {
			prefix = "Bearer "
		}
		out = append(out, domain.MCPServerVariable{
			Name:      k,
			SecretRef: domain.SecretRef(strings.TrimSpace(ref)),
			Sensitive: true,
			Prefix:    prefix,
		})
	}
	return out, nil
}

func newMCPAddCmd(st *rootState) *cobra.Command {
	var (
		scope             mcpScopeFlags
		transportType     string
		command           string
		argsList          []string
		urlFlag           string
		envFlags          []string
		envSecretFlags    []string
		envSecretRefFlags []string
		headerFlags       []string
		headerSecretFlags []string
		headerSecretRefs  []string
		headerPrefixFlags []string
		oauthClientID     string
		oauthClientSecret string
		oauthSecretRef    string
		oauthEnabled      bool
		disabledFlag      bool
	)
	cmd := &cobra.Command{
		Use:   "add <name> [-- <command-args>...]",
		Short: "Add or update a client MCP server",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name, err := domain.ValidateMCPServerName(args[0])
			if err != nil {
				return err
			}
			finalArgs := append([]string(nil), argsList...)
			if len(args) > 1 {
				finalArgs = append(finalArgs, args[1:]...)
			}
			envVars, err := buildMCPVars(envFlags, envSecretFlags, envSecretRefFlags, nil, false)
			if err != nil {
				return err
			}
			headerVars, err := buildMCPVars(headerFlags, headerSecretFlags, headerSecretRefs, headerPrefixFlags, true)
			if err != nil {
				return err
			}

			var oauthCfg *domain.MCPOAuthConfig
			if oauthEnabled || strings.TrimSpace(oauthClientID) != "" || strings.TrimSpace(oauthClientSecret) != "" || strings.TrimSpace(oauthSecretRef) != "" {
				oauthCfg = &domain.MCPOAuthConfig{
					ClientID: strings.TrimSpace(oauthClientID),
				}
				if strings.TrimSpace(oauthSecretRef) != "" {
					oauthCfg.ClientSecret = &domain.MCPServerVariable{
						Name:      "client_secret",
						SecretRef: domain.SecretRef(strings.TrimSpace(oauthSecretRef)),
						Sensitive: true,
					}
				} else if strings.TrimSpace(oauthClientSecret) != "" {
					oauthCfg.ClientSecret = &domain.MCPServerVariable{
						Name:      "client_secret",
						Value:     oauthClientSecret,
						Sensitive: true,
					}
				}
			}

			tr, err := domain.ValidateMCPServerTransport(domain.MCPServerTransport{
				Type:    transportType,
				Command: command,
				Args:    finalArgs,
				Env:     envVars,
				URL:     urlFlag,
				Headers: headerVars,
				OAuth:   oauthCfg,
			})
			if err != nil {
				return err
			}

			enabled := !disabledFlag
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				target, err := scope.resolve(ctx, a)
				if err != nil {
					return err
				}
				view, err := a.UpsertMCPServer(ctx, domain.MCPServerUpsertInput{
					Name:      name,
					ProjectID: target.ProjectID,
					Enabled:   &enabled,
					Transport: &tr,
				})
				if err != nil {
					return err
				}
				if st.asJSON {
					return st.writeJSON(cmd, view)
				}
				return writeMCPServerDetails(cmd.OutOrStdout(), view)
			})
		},
	}
	scope.bind(cmd, false)
	cmd.Flags().StringVar(&transportType, "transport", "", "Transport type: stdio or http (inferred from --command or --url)")
	cmd.Flags().StringVar(&command, "command", "", "Command to launch for stdio transport")
	cmd.Flags().StringArrayVar(&argsList, "arg", nil, "Command argument for stdio transport (repeatable)")
	cmd.Flags().StringVar(&urlFlag, "url", "", "Endpoint URL for http transport")
	cmd.Flags().StringArrayVar(&envFlags, "env", nil, "Plaintext environment variable KEY=VALUE for stdio (repeatable)")
	cmd.Flags().StringArrayVar(&envSecretFlags, "env-secret", nil, "Secret environment variable KEY=VALUE stored in xocode secret store (repeatable)")
	cmd.Flags().StringArrayVar(&envSecretRefFlags, "env-secret-ref", nil, "Existing secret reference KEY=REF (or op://...) for stdio env (repeatable)")
	cmd.Flags().StringArrayVar(&headerFlags, "header", nil, "Plaintext HTTP header NAME=VALUE (repeatable)")
	cmd.Flags().StringArrayVar(&headerSecretFlags, "header-secret", nil, "Secret HTTP header NAME=VALUE stored in xocode secret store (repeatable)")
	cmd.Flags().StringArrayVar(&headerSecretRefs, "header-secret-ref", nil, "Existing secret reference NAME=REF (or op://...) for HTTP header (repeatable)")
	cmd.Flags().StringArrayVar(&headerPrefixFlags, "header-prefix", nil, "Value prefix NAME=PREFIX for secret HTTP header (repeatable)")
	cmd.Flags().BoolVar(&oauthEnabled, "oauth", false, "Enable OAuth authentication for HTTP transport")
	cmd.Flags().StringVar(&oauthClientID, "oauth-client-id", "", "OAuth client ID for HTTP transport")
	cmd.Flags().StringVar(&oauthClientSecret, "oauth-client-secret", "", "OAuth client secret (stored in xocode secret store)")
	cmd.Flags().StringVar(&oauthSecretRef, "oauth-client-secret-ref", "", "Existing secret reference for OAuth client secret")
	cmd.Flags().BoolVar(&disabledFlag, "disabled", false, "Add the server in disabled state")
	return cmd
}

func newMCPListCmd(st *rootState) *cobra.Command {
	var scope mcpScopeFlags
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List configured client MCP servers",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				target, err := scope.resolve(ctx, a)
				if err != nil {
					return err
				}
				res, err := a.ListMCPServers(ctx, target)
				if err != nil {
					return err
				}
				if st.asJSON {
					return st.writeJSON(cmd, res)
				}
				if len(res.Servers) == 0 {
					fmt.Fprintln(cmd.OutOrStdout(), "No client MCP servers configured.")
					return nil
				}
				w := newTabWriter(cmd.OutOrStdout())
				fmt.Fprintln(w, "NAME\tSCOPE\tTRANSPORT\tENABLED\tOAUTH\tSTATUS")
				for _, srv := range res.Servers {
					fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n",
						srv.Name,
						formatMCPScope(srv),
						formatMCPTransportShort(srv.Transport),
						formatBoolOnOff(srv.Enabled),
						formatMCPOAuthShort(srv.OAuth),
						formatMCPStatusShort(srv),
					)
				}
				return w.Flush()
			})
		},
	}
	scope.bind(cmd, true)
	return cmd
}

func newMCPGetCmd(st *rootState) *cobra.Command {
	var scope mcpScopeFlags
	cmd := &cobra.Command{
		Use:   "get <name>",
		Short: "Inspect a client MCP server configuration",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name, err := domain.ValidateMCPServerName(args[0])
			if err != nil {
				return err
			}
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				target, err := scope.resolve(ctx, a)
				if err != nil {
					return err
				}
				view, err := a.GetMCPServer(ctx, domain.MCPServerGetInput{
					Name:   name,
					Target: target,
				})
				if err != nil {
					return err
				}
				if st.asJSON {
					return st.writeJSON(cmd, view)
				}
				return writeMCPServerDetails(cmd.OutOrStdout(), view)
			})
		},
	}
	scope.bind(cmd, true)
	return cmd
}

func newMCPRemoveCmd(st *rootState) *cobra.Command {
	var scope mcpScopeFlags
	cmd := &cobra.Command{
		Use:     "remove <name>",
		Aliases: []string{"rm"},
		Short:   "Remove a client MCP server or scope override",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name, err := domain.ValidateMCPServerName(args[0])
			if err != nil {
				return err
			}
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				target, err := scope.resolve(ctx, a)
				if err != nil {
					return err
				}
				removed, err := a.RemoveMCPServer(ctx, domain.MCPServerRemoveInput{
					Name:   name,
					Target: target,
				})
				if err != nil {
					return err
				}
				if !removed {
					return fmt.Errorf("MCP server %q not found in %s scope", name, target.Scope())
				}
				return st.writeResult(cmd, map[string]any{
					"name":    name,
					"scope":   target.Scope(),
					"removed": true,
				}, "Removed MCP server %s (%s scope)\n", name, target.Scope())
			})
		},
	}
	scope.bind(cmd, true)
	return cmd
}

func newMCPToggleCmd(st *rootState, enable bool) *cobra.Command {
	var scope mcpScopeFlags
	verb := "disable"
	short := "Disable a client MCP server"
	if enable {
		verb = "enable"
		short = "Enable a client MCP server"
	}
	cmd := &cobra.Command{
		Use:   verb + " <name>",
		Short: short,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name, err := domain.ValidateMCPServerName(args[0])
			if err != nil {
				return err
			}
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				target, err := scope.resolve(ctx, a)
				if err != nil {
					return err
				}
				view, err := a.ToggleMCPServer(ctx, domain.MCPServerToggleInput{
					Name:    name,
					Target:  target,
					Enabled: enable,
				})
				if err != nil {
					return err
				}
				if st.asJSON {
					return st.writeJSON(cmd, view)
				}
				state := "disabled"
				if view.Enabled {
					state = "enabled"
				}
				fmt.Fprintf(cmd.OutOrStdout(), "MCP server %s is now %s (%s scope)\n", view.Name, state, target.Scope())
				return nil
			})
		},
	}
	scope.bind(cmd, true)
	return cmd
}

func newMCPTestCmd(st *rootState) *cobra.Command {
	var (
		scope   mcpScopeFlags
		timeout time.Duration
	)
	cmd := &cobra.Command{
		Use:   "test <name>",
		Short: "Probe connectivity and tool discovery for a client MCP server",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name, err := domain.ValidateMCPServerName(args[0])
			if err != nil {
				return err
			}
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				target, err := scope.resolve(ctx, a)
				if err != nil {
					return err
				}
				status, err := a.TestMCPServer(ctx, domain.MCPServerTestInput{
					Name:      name,
					Target:    target,
					TimeoutMs: int(timeout.Milliseconds()),
				})
				if err != nil {
					return err
				}
				if st.asJSON {
					if err := st.writeJSON(cmd, status); err != nil {
						return err
					}
					if !status.OK {
						return fmt.Errorf("MCP server %s health check failed: %s", name, status.Error)
					}
					return nil
				}
				out := cmd.OutOrStdout()
				if status.OK {
					info := ""
					if status.ServerName != "" {
						info = fmt.Sprintf(" (%s %s)", status.ServerName, status.ServerVersion)
					}
					fmt.Fprintf(out, "OK: %s%s · %d tools · %dms\n", name, strings.TrimRight(info, " "), status.ToolCount, status.LatencyMs)
					return nil
				}
				fmt.Fprintf(out, "FAILED: %s · %dms · %s\n", name, status.LatencyMs, status.Error)
				return fmt.Errorf("MCP server %s health check failed: %s", name, status.Error)
			})
		},
	}
	scope.bind(cmd, true)
	cmd.Flags().DurationVar(&timeout, "timeout", 5*time.Second, "Maximum duration to wait for server handshake (capped at 15s)")
	return cmd
}

func newMCPAuthCmd(st *rootState) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "auth",
		Short: "Manage OAuth credentials for HTTP client MCP servers",
	}
	cmd.AddCommand(
		newMCPAuthLoginCmd(st),
		newMCPAuthLogoutCmd(st),
		newMCPAuthStatusCmd(st),
	)
	return cmd
}

func newMCPAuthLoginCmd(st *rootState) *cobra.Command {
	var (
		scope       mcpScopeFlags
		scopes      []string
		redirectURL string
		noBrowser   bool
		codeFlag    string
		stateFlag   string
		flowFlag    string
		timeout     time.Duration
	)
	cmd := &cobra.Command{
		Use:   "login <name>",
		Short: "Authenticate an HTTP client MCP server with OAuth",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name, err := domain.ValidateMCPServerName(args[0])
			if err != nil {
				return err
			}
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				code := strings.TrimSpace(codeFlag)
				state := strings.TrimSpace(stateFlag)
				flowID := strings.TrimSpace(flowFlag)
				if code != "" || flowID != "" || state != "" {
					if flowID == "" {
						flowID = app.MCPOAuthServerFlowID(name)
					}
					status, err := a.CompleteMCPOAuth(ctx, domain.MCPOAuthCompleteInput{
						FlowID:    flowID,
						Code:      code,
						State:     state,
						TimeoutMs: int(timeout.Milliseconds()),
					})
					if err != nil {
						return err
					}
					if st.asJSON {
						return st.writeJSON(cmd, status)
					}
					return writeMCPOAuthStatus(cmd.OutOrStdout(), name, status)
				}

				target, err := scope.resolve(ctx, a)
				if err != nil {
					return err
				}
				started, err := a.StartMCPOAuth(ctx, domain.MCPOAuthStartInput{
					Name:        name,
					Target:      target,
					Scopes:      scopes,
					RedirectURL: redirectURL,
					NoBrowser:   noBrowser,
				})
				if err != nil {
					return err
				}

				if !st.asJSON {
					errOut := cmd.ErrOrStderr()
					fmt.Fprintf(errOut, "Authorize MCP server %s (flow %s):\n  %s\n", name, started.FlowID, started.AuthorizationURL)
					fmt.Fprintf(errOut, "%s\n", started.Instructions)
				}
				if !noBrowser {
					if err := browser.OpenURL(started.AuthorizationURL); err != nil && !st.asJSON {
						fmt.Fprintf(cmd.ErrOrStderr(), "Could not open browser automatically (%v). Open the URL above manually.\n", err)
					}
				}

				customRedirect := strings.TrimSpace(redirectURL) != ""
				if (noBrowser || customRedirect) && st.isInteractive(cmd) {
					reader := bufio.NewReader(cmd.InOrStdin())
					var lastErr error
					for {
						if customRedirect {
							fmt.Fprint(cmd.ErrOrStderr(), "Paste full callback URL or code=...&state=...: ")
						} else {
							fmt.Fprint(cmd.ErrOrStderr(), "Paste full callback URL or code=...&state=... (or press Enter to wait for local callback): ")
						}
						line, readErr := reader.ReadString('\n')
						code = strings.TrimSpace(line)
						if code == "" && readErr != nil {
							if lastErr != nil {
								return lastErr
							}
							return readErr
						}
						status, err := a.CompleteMCPOAuth(ctx, domain.MCPOAuthCompleteInput{
							FlowID:    started.FlowID,
							Code:      code,
							State:     state,
							TimeoutMs: int(timeout.Milliseconds()),
						})
						if err == nil {
							if st.asJSON {
								return st.writeJSON(cmd, status)
							}
							return writeMCPOAuthStatus(cmd.OutOrStdout(), name, status)
						}
						if readErr != nil || !isRetryableMCPOAuthInputError(err) || ctx.Err() != nil || !time.Now().UTC().Before(started.ExpiresAt) {
							return err
						}
						lastErr = err
						fmt.Fprintf(cmd.ErrOrStderr(), "%v\n", err)
					}
				}

				status, err := a.CompleteMCPOAuth(ctx, domain.MCPOAuthCompleteInput{
					FlowID:    started.FlowID,
					Code:      code,
					State:     state,
					TimeoutMs: int(timeout.Milliseconds()),
				})
				if err != nil {
					return err
				}
				if st.asJSON {
					return st.writeJSON(cmd, status)
				}
				return writeMCPOAuthStatus(cmd.OutOrStdout(), name, status)
			})
		},
	}
	scope.bind(cmd, true)
	cmd.Flags().StringArrayVar(&scopes, "scope", nil, "OAuth scope to request (repeatable)")
	cmd.Flags().StringVar(&redirectURL, "redirect-url", "", "Override OAuth redirect URL")
	cmd.Flags().BoolVar(&noBrowser, "no-browser", false, "Do not attempt to open a local browser (headless/remote mode)")
	cmd.Flags().StringVar(&codeFlag, "code", "", "Full callback URL, query string (code=...&state=...), or authorization code (with --state) to complete a pending login flow")
	cmd.Flags().StringVar(&stateFlag, "state", "", "OAuth state value when completing login with a bare authorization code")
	cmd.Flags().StringVar(&flowFlag, "flow", "", "Pending OAuth flow ID to complete")
	cmd.Flags().DurationVar(&timeout, "timeout", 2*time.Minute, "Maximum time to wait for OAuth callback")
	return cmd
}

func newMCPAuthLogoutCmd(st *rootState) *cobra.Command {
	var scope mcpScopeFlags
	cmd := &cobra.Command{
		Use:   "logout <name>",
		Short: "Revoke and remove stored OAuth credentials for an MCP server",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name, err := domain.ValidateMCPServerName(args[0])
			if err != nil {
				return err
			}
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				target, err := scope.resolve(ctx, a)
				if err != nil {
					return err
				}
				status, err := a.LogoutMCPOAuth(ctx, domain.MCPOAuthLogoutInput{
					Name:   name,
					Target: target,
				})
				if err != nil {
					return err
				}
				if st.asJSON {
					return st.writeJSON(cmd, status)
				}
				fmt.Fprintf(cmd.OutOrStdout(), "Removed OAuth credentials for %s\n", name)
				return nil
			})
		},
	}
	scope.bind(cmd, true)
	return cmd
}

func newMCPAuthStatusCmd(st *rootState) *cobra.Command {
	var scope mcpScopeFlags
	cmd := &cobra.Command{
		Use:   "status <name>",
		Short: "Show OAuth authentication status for an MCP server",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name, err := domain.ValidateMCPServerName(args[0])
			if err != nil {
				return err
			}
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				target, err := scope.resolve(ctx, a)
				if err != nil {
					return err
				}
				status, err := a.GetMCPOAuthStatus(ctx, domain.MCPOAuthStatusInput{
					Name:   name,
					Target: target,
				})
				if err != nil {
					return err
				}
				if st.asJSON {
					return st.writeJSON(cmd, status)
				}
				return writeMCPOAuthStatus(cmd.OutOrStdout(), name, status)
			})
		},
	}
	scope.bind(cmd, true)
	return cmd
}

func writeMCPServerDetails(w io.Writer, view domain.MCPServerView) error {
	fmt.Fprintf(w, "Name:       %s\n", view.Name)
	fmt.Fprintf(w, "Enabled:    %s\n", formatBoolOnOff(view.Enabled))
	fmt.Fprintf(w, "Scope:      %s\n", formatMCPScope(view))
	fmt.Fprintf(w, "Transport:  %s\n", view.Transport.Type)
	if view.Transport.Type == "stdio" {
		fmt.Fprintf(w, "Command:    %s\n", view.Transport.Command)
		if len(view.Transport.Args) > 0 {
			fmt.Fprintf(w, "Args:       %s\n", strings.Join(view.Transport.Args, " "))
		}
		if len(view.Transport.Env) > 0 {
			fmt.Fprintln(w, "Env:")
			for _, v := range view.Transport.Env {
				fmt.Fprintf(w, "  %s = %s\n", v.Name, formatMCPVarValue(v))
			}
		}
	} else {
		fmt.Fprintf(w, "URL:        %s\n", view.Transport.URL)
		if len(view.Transport.Headers) > 0 {
			fmt.Fprintln(w, "Headers:")
			for _, v := range view.Transport.Headers {
				fmt.Fprintf(w, "  %s: %s\n", v.Name, formatMCPVarValue(v))
			}
		}
		if view.OAuth.Configured {
			fmt.Fprintf(w, "OAuth:      %s\n", formatMCPOAuthShort(view.OAuth))
			if view.OAuth.ClientID != "" {
				fmt.Fprintf(w, "Client ID:  %s\n", view.OAuth.ClientID)
			}
			if view.OAuth.ExpiresAt != nil {
				fmt.Fprintf(w, "Expires At: %s\n", view.OAuth.ExpiresAt.UTC().Format(time.RFC3339))
			}
		}
	}
	if len(view.ResolutionErrors) > 0 {
		fmt.Fprintln(w, "Errors:")
		for _, resErr := range view.ResolutionErrors {
			fmt.Fprintf(w, "  - %s\n", resErr.Message)
		}
	}
	return nil
}

func writeMCPOAuthStatus(w io.Writer, name string, status domain.MCPOAuthStatus) error {
	fmt.Fprintf(w, "Server:        %s\n", name)
	fmt.Fprintf(w, "Configured:    %v\n", status.Configured)
	fmt.Fprintf(w, "Authenticated: %v\n", status.Authenticated)
	if status.ClientID != "" {
		fmt.Fprintf(w, "Client ID:     %s\n", status.ClientID)
	}
	if status.ExpiresAt != nil {
		fmt.Fprintf(w, "Expires At:    %s\n", status.ExpiresAt.UTC().Format(time.RFC3339))
	}
	if status.Expired {
		fmt.Fprintln(w, "Expired:       true")
	}
	if status.HasRefreshToken {
		fmt.Fprintln(w, "Refreshable:   true")
	}
	if status.Error != "" {
		fmt.Fprintf(w, "Error:         %s\n", status.Error)
	}
	return nil
}

func formatMCPVarValue(v domain.MCPServerVariable) string {
	if domain.IsSensitiveMCPVariable(v) {
		if v.SecretRef != "" {
			if v.Prefix != "" {
				return fmt.Sprintf("%s<secret:%s>", v.Prefix, v.SecretRef)
			}
			return fmt.Sprintf("<secret:%s>", v.SecretRef)
		}
		return "<redacted>"
	}
	return v.Value
}

func formatMCPScope(v domain.MCPServerView) string {
	if len(v.OverriddenIn) == 0 {
		return string(v.DefinedIn)
	}
	parts := make([]string, 0, len(v.OverriddenIn))
	for _, s := range v.OverriddenIn {
		parts = append(parts, string(s))
	}
	return fmt.Sprintf("%s (override: %s)", v.DefinedIn, strings.Join(parts, ","))
}

func formatMCPTransportShort(tr domain.MCPServerTransport) string {
	if tr.Type == "stdio" {
		return "stdio: " + tr.Command
	}
	return "http: " + tr.URL
}

func formatMCPOAuthShort(o domain.MCPOAuthStatus) string {
	if !o.Configured {
		return "-"
	}
	if o.Error != "" {
		return "error"
	}
	if !o.Authenticated {
		return "login required"
	}
	if o.Expired {
		if o.HasRefreshToken {
			return "expired (refreshable)"
		}
		return "expired"
	}
	return "authenticated"
}

func formatMCPStatusShort(v domain.MCPServerView) string {
	if !v.Enabled {
		return "disabled"
	}
	if len(v.ResolutionErrors) > 0 {
		return "error: " + v.ResolutionErrors[0].Message
	}
	return "ready"
}

func formatBoolOnOff(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

func isRetryableMCPOAuthInputError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "OAuth state mismatch") || strings.Contains(msg, "OAuth authorization code is required")
}

func (s *rootState) isInteractive(cmd *cobra.Command) bool {
	if s.cfg.interactiveCheck != nil {
		return s.cfg.interactiveCheck(cmd.InOrStdin(), cmd.OutOrStdout())
	}
	return IsInteractiveTTY(cmd.InOrStdin(), cmd.OutOrStdout())
}
