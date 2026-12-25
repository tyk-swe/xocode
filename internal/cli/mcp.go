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
		Short: "Manage client MCP servers and the external MCP endpoint",
	}
	cmd.AddCommand(
		newMCPAddCmd(st),
		newMCPListCmd(st),
		newMCPGetCmd(st),
		newMCPRemoveCmd(st),
		newMCPToggleCmd(st, true),
		newMCPToggleCmd(st, false),
		newMCPTestCmd(st),
		newMCPAuthCmd(st),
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
