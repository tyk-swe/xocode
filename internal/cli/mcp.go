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
		Short: "Manage client MCP servers, the external MCP endpoint, and built-in tool approvals",
	}
	cmd.AddCommand(
		newMCPAddCmd(st),
		newMCPImportCmd(st),
		newMCPListCmd(st),
		newMCPGetCmd(st),
		newMCPRemoveCmd(st),
		newMCPToggleCmd(st, true),
		newMCPToggleCmd(st, false),
		newMCPTestCmd(st),
		newMCPAuthCmd(st),
		newMCPURLCmd(st),
		newMCPTokenCmd(st),
		newMCPApprovalCmd(st),
	)
	return cmd
}

func newMCPImportCmd(st *rootState) *cobra.Command {
	var (
		scope  mcpScopeFlags
		from   string
		dryRun bool
	)
	cmd := &cobra.Command{
		Use:   "import",
		Short: "Import MCP servers configured in Claude Code and Codex",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			switch from {
			case mcpImportClaude, mcpImportCodex, mcpImportAll:
			default:
				return fmt.Errorf("invalid --from %q (expected claude, codex, or all)", from)
			}
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				var target domain.MCPServerTarget
				var projectRoot string
				if strings.TrimSpace(scope.project) != "" {
					proj, err := resolveProjectForFlag(ctx, a, scope.project, false)
					if err != nil {
						return err
					}
					target.ProjectID, projectRoot = proj.ID, proj.WorkspaceRoot
				}
				cfg, err := a.Config(ctx)
				if err != nil {
					return err
				}
				candidates, err := readMCPImportSources(mcpImportSources(from, projectRoot, cfg.Providers))
				if err != nil {
					return err
				}
				existing, err := a.ListMCPServers(ctx, target)
				if err != nil {
					return err
				}
				res := planMCPImport(candidates, existing.Servers)
				res.DryRun = dryRun
				for i := range res.Imported {
					srv := &res.Imported[i]
					if !dryRun {
						if _, err := a.UpsertMCPServer(ctx, domain.MCPServerUpsertInput{
							Name:      srv.Name,
							ProjectID: target.ProjectID,
							Enabled:   srv.Enabled,
							Transport: &srv.Transport,
						}); err != nil {
							return fmt.Errorf("import MCP server %q: %w", srv.Name, err)
						}
					}
					srv.Transport = domain.RedactMCPServerTransport(srv.Transport)
				}
				if st.asJSON {
					return st.writeJSON(cmd, res)
				}
				writeMCPImportResult(cmd.OutOrStdout(), res)
				return nil
			})
		},
	}
	scope.bind(cmd, false)
	cmd.Flags().StringVar(&from, "from", mcpImportAll, "Agent to import from: claude, codex, or all")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Show what would be imported without changing anything")
	return cmd
}

func writeMCPImportResult(w io.Writer, res mcpImportResult) {
	verb := "Imported"
	if res.DryRun {
		verb = "Would import"
	}
	for _, srv := range res.Imported {
		fmt.Fprintf(w, "%s %s (%s) from %s\n", verb, srv.Name, formatMCPTransportShort(srv.Transport), srv.Source)
	}
	manual := false
	for _, skip := range res.Skipped {
		manual = manual || skip.Manual
		fmt.Fprintf(w, "Skipped %s from %s: %s\n", skip.Name, skip.Source, skip.Reason)
	}
	fmt.Fprintf(w, "%s %d, skipped %d.\n", verb, len(res.Imported), len(res.Skipped))
	if manual {
		fmt.Fprintln(w, "Add servers that could not be imported with `xocode mcp add <name>`, passing credentials through --env-secret or --header-secret.")
	}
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

func newMCPApprovalCmd(st *rootState) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "approval",
		Aliases: []string{"approvals"},
		Short:   "Inspect, revoke, and reset persisted built-in tool approvals",
	}
	cmd.AddCommand(
		newMCPApprovalListCmd(st),
		newMCPApprovalRevokeCmd(st),
		newMCPApprovalResetCmd(st),
	)
	return cmd
}

func newMCPApprovalListCmd(st *rootState) *cobra.Command {
	var (
		projectFlag  string
		providerFlag string
	)
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List persisted per-project built-in tool approvals",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				projectID, err := resolveOptionalProjectID(ctx, a, projectFlag)
				if err != nil {
					return err
				}
				approvals, err := a.ListProjectToolApprovals(ctx, projectID, domain.ProviderInstanceID(strings.TrimSpace(providerFlag)))
				if err != nil {
					return err
				}
				return writeList(st, cmd, approvals, "No persisted tool approvals found.", "PROJECT\tPROVIDER\tTOOL\tTHREAD\tGRANTED AT", func(w io.Writer, approval domain.ProjectToolApproval) {
					fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n",
						approval.ProjectID,
						approval.ProviderInstanceID,
						approval.ToolName,
						valueOrDash(string(approval.ThreadID)),
						approval.CreatedAt.UTC().Format(time.RFC3339),
					)
				})
			})
		},
	}
	cmd.Flags().StringVar(&projectFlag, "project", "", "Filter by project ID or path")
	cmd.Flags().StringVar(&providerFlag, "provider", "", "Filter by provider instance ID")
	return cmd
}

func newMCPApprovalRevokeCmd(st *rootState) *cobra.Command {
	var (
		projectFlag  string
		providerFlag string
	)
	cmd := &cobra.Command{
		Use:   "revoke <tool-name>",
		Short: "Revoke one persisted built-in tool approval",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			toolName := strings.TrimSpace(args[0])
			if toolName == "" {
				return fmt.Errorf("tool name is required")
			}
			providerID := domain.ProviderInstanceID(strings.TrimSpace(providerFlag))
			if providerID == "" {
				return fmt.Errorf("--provider is required")
			}
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				target := strings.TrimSpace(projectFlag)
				if target == "" {
					target = "."
				}
				proj, err := a.ResolveProject(ctx, target)
				if err != nil {
					return err
				}
				revoked, err := a.RevokeProjectToolApproval(ctx, proj.ID, providerID, toolName)
				if err != nil {
					return err
				}
				if !revoked {
					return fmt.Errorf("persisted approval for %s (%s) in project %s was not found", toolName, providerID, proj.ID)
				}
				return st.writeResult(cmd, map[string]any{
					"projectId":          proj.ID,
					"providerInstanceId": providerID,
					"toolName":           toolName,
					"revoked":            true,
				}, "Revoked approval for %s (%s) in project %s\n", toolName, providerID, proj.ID)
			})
		},
	}
	cmd.Flags().StringVar(&projectFlag, "project", "", "Project ID or path (defaults to current directory)")
	cmd.Flags().StringVar(&providerFlag, "provider", "", "Provider instance ID (required)")
	return cmd
}

func newMCPApprovalResetCmd(st *rootState) *cobra.Command {
	var (
		projectFlag  string
		providerFlag string
	)
	cmd := &cobra.Command{
		Use:   "reset",
		Short: "Reset persisted built-in tool approvals",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				projectID, err := resolveOptionalProjectID(ctx, a, projectFlag)
				if err != nil {
					return err
				}
				providerID := domain.ProviderInstanceID(strings.TrimSpace(providerFlag))
				count, err := a.ResetProjectToolApprovals(ctx, projectID, providerID)
				if err != nil {
					return err
				}
				return st.writeResult(cmd, map[string]any{
					"projectId":          projectID,
					"providerInstanceId": providerID,
					"revoked":            count,
				}, "Reset %d persisted tool approval(s)\n", count)
			})
		},
	}
	cmd.Flags().StringVar(&projectFlag, "project", "", "Limit reset to one project ID or path")
	cmd.Flags().StringVar(&providerFlag, "provider", "", "Limit reset to one provider instance ID")
	return cmd
}
