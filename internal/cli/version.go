package cli

import (
	"cmp"
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"

	"github.com/spf13/cobra"
)

const (
	defaultVersion   = "0.1.0"
	defaultCommit    = "dev"
	defaultBuildDate = "unknown"
)

// Overrideable via -ldflags "-X github.com/tyk-swe/xocode/internal/cli.Version=...".
var (
	Version   = defaultVersion
	Commit    = defaultCommit
	BuildDate = defaultBuildDate
)

type BuildInfo struct {
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	BuildDate string `json:"buildDate"`
	GoVersion string `json:"goVersion"`
	OS        string `json:"os"`
	Arch      string `json:"arch"`
}

func currentBuildInfo() BuildInfo {
	info, _ := debug.ReadBuildInfo()
	return ResolveBuildInfo(Version, Commit, BuildDate, info)
}

func ResolveBuildInfo(version, commit, buildDate string, info *debug.BuildInfo) BuildInfo {
	if info != nil {
		if (version == "" || version == defaultVersion) && info.Main.Version != "" && info.Main.Version != "(devel)" {
			version = strings.TrimPrefix(info.Main.Version, "v")
		}
		var rev, vcsTime string
		var modified bool
		for _, setting := range info.Settings {
			switch setting.Key {
			case "vcs.revision":
				rev = setting.Value
			case "vcs.time":
				vcsTime = setting.Value
			case "vcs.modified":
				modified = setting.Value == "true"
			}
		}
		if (commit == "" || commit == defaultCommit) && rev != "" {
			if len(rev) > 12 {
				rev = rev[:12]
			}
			if modified {
				rev += "-dirty"
			}
			commit = rev
		}
		if (buildDate == "" || buildDate == defaultBuildDate) && vcsTime != "" {
			buildDate = vcsTime
		}
	}
	return BuildInfo{
		Version:   cmp.Or(version, defaultVersion),
		Commit:    cmp.Or(commit, defaultCommit),
		BuildDate: cmp.Or(buildDate, defaultBuildDate),
		GoVersion: runtime.Version(),
		OS:        runtime.GOOS,
		Arch:      runtime.GOARCH,
	}
}

func newVersionCmd(st *rootState) *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print xocode version and build information",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			info := currentBuildInfo()
			if st.asJSON {
				return st.writeJSON(cmd, info)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "xocode %s (commit %s, built %s, %s %s/%s)\n",
				info.Version, info.Commit, info.BuildDate, info.GoVersion, info.OS, info.Arch)
			return nil
		},
	}
}
