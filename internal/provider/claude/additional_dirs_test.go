package claude

import (
	"slices"
	"testing"
)

func TestBuildCLIArgsEmitsRepeatableAddDir(t *testing.T) {
	t.Parallel()

	withoutDirs := BuildCLIArgs(LaunchOptions{Model: "sonnet"})
	if slices.Contains(withoutDirs, "--add-dir") {
		t.Fatalf("expected no --add-dir when AdditionalDirs is empty, got %v", withoutDirs)
	}

	withDirs := BuildCLIArgs(LaunchOptions{
		Model:          "sonnet",
		AdditionalDirs: []string{"/workspace/backend", "  ", "/workspace/shared"},
	})
	var got []string
	for i := 0; i < len(withDirs); i++ {
		if withDirs[i] == "--add-dir" && i+1 < len(withDirs) {
			got = append(got, withDirs[i+1])
		}
	}
	want := []string{"/workspace/backend", "/workspace/shared"}
	if !slices.Equal(got, want) {
		t.Fatalf("expected --add-dir args %v, got %v (full args: %v)", want, got, withDirs)
	}
}
