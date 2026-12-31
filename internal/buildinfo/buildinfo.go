package buildinfo

import (
	"cmp"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
)

const (
	devVersion = "dev"
	unknown    = "unknown"
)

// Release builds set this with -ldflags "-X github.com/tyk-swe/xocode/internal/buildinfo.version=<version>".
var version string

type Info struct {
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	BuildDate string `json:"buildDate"`
	GoVersion string `json:"goVersion"`
	OS        string `json:"os"`
	Arch      string `json:"arch"`
}

var current = sync.OnceValue(func() Info {
	info, _ := debug.ReadBuildInfo()
	return resolve(version, info)
})

func Current() Info { return current() }

func resolve(ldflagsVersion string, info *debug.BuildInfo) Info {
	return Info{
		Version:   strings.TrimPrefix(cmp.Or(strings.TrimSpace(ldflagsVersion), moduleVersion(info), devVersion), "v"),
		Commit:    cmp.Or(commit(info), unknown),
		BuildDate: cmp.Or(setting(info, "vcs.time"), unknown),
		GoVersion: runtime.Version(),
		OS:        runtime.GOOS,
		Arch:      runtime.GOARCH,
	}
}

func moduleVersion(info *debug.BuildInfo) string {
	if info == nil || info.Main.Version == "(devel)" {
		return ""
	}
	return info.Main.Version
}

func commit(info *debug.BuildInfo) string {
	rev := setting(info, "vcs.revision")
	if rev == "" {
		return ""
	}
	short := rev[:min(len(rev), 12)]
	if setting(info, "vcs.modified") == "true" {
		return short + "-dirty"
	}
	return short
}

func setting(info *debug.BuildInfo, key string) string {
	if info == nil {
		return ""
	}
	for _, s := range info.Settings {
		if s.Key == key {
			return s.Value
		}
	}
	return ""
}
