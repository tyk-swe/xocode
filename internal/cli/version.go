package cli

import (
	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/buildinfo"
)

func newVersionCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print xocode version and build information",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			info := buildinfo.Current()
			return st.writeResult(cmd, info, "xocode %s (commit %s, built %s, %s %s/%s)\n",
				info.Version, info.Commit, info.BuildDate, info.GoVersion, info.OS, info.Arch)
		},
	}
}
