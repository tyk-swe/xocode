package cli

import (
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/app"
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
