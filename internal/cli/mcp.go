package cli

import (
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
