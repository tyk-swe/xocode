package buildinfo

import (
	"runtime/debug"
	"testing"
)

func TestResolve(t *testing.T) {
	t.Parallel()
	stamped := &debug.BuildInfo{
		Main: debug.Module{Version: "v0.9.1"},
		Settings: []debug.BuildSetting{
			{Key: "vcs.revision", Value: "abcdef0123456789deadbeef"},
			{Key: "vcs.time", Value: "2026-12-01T12:00:00Z"},
			{Key: "vcs.modified", Value: "true"},
		},
	}
	tests := []struct {
		name    string
		ldflags string
		info    *debug.BuildInfo
		want    Info
	}{
		{
			name: "module version and VCS stamps fill an unset ldflags version",
			info: stamped,
			want: Info{Version: "0.9.1", Commit: "abcdef012345-dirty", BuildDate: "2026-12-01T12:00:00Z"},
		},
		{
			name:    "ldflags version wins over the module version",
			ldflags: "v1.2.3",
			info:    stamped,
			want:    Info{Version: "1.2.3", Commit: "abcdef012345-dirty", BuildDate: "2026-12-01T12:00:00Z"},
		},
		{
			name: "unversioned build without VCS stamps",
			info: &debug.BuildInfo{Main: debug.Module{Version: "(devel)"}},
			want: Info{Version: "dev", Commit: "unknown", BuildDate: "unknown"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := resolve(tt.ldflags, tt.info)
			if got.Version != tt.want.Version || got.Commit != tt.want.Commit || got.BuildDate != tt.want.BuildDate {
				t.Fatalf("resolve() = %+v, want version %q commit %q date %q", got, tt.want.Version, tt.want.Commit, tt.want.BuildDate)
			}
		})
	}
}
