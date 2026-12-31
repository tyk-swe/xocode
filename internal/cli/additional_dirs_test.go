package cli_test

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tyk-swe/xocode/internal/cli"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
)

func TestCLIThreadStartAddDir(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	primary := newCLIRepo(t, "frontend")
	extraA := filepath.Join(t.TempDir(), "backend")
	extraB := filepath.Join(t.TempDir(), "shared")
	if err := os.MkdirAll(extraA, 0o755); err != nil {
		t.Fatalf("mkdir extraA: %v", err)
	}
	if err := os.MkdirAll(extraB, 0o755); err != nil {
		t.Fatalf("mkdir extraB: %v", err)
	}
	canonA, err := filepath.EvalSymlinks(extraA)
	if err != nil {
		t.Fatalf("eval extraA: %v", err)
	}
	canonB, err := filepath.EvalSymlinks(extraB)
	if err != nil {
		t.Fatalf("eval extraB: %v", err)
	}

	adapters := []provider.ProviderAdapter{mock.New(mock.WithInstanceID("mock"))}
	stdout, stderr, err := runCLI(t, homeDir, adapters,
		"thread", "start",
		"--project", primary,
		"--provider", "mock",
		"--add-dir", extraA,
		"--add-dir", extraB,
		"--add-dir", extraA,
		"--wait=false",
		"--json",
	)
	if err != nil {
		t.Fatalf("thread start --add-dir failed: %v\nstderr: %s", err, stderr)
	}
	var payload struct {
		Thread domain.AppThread `json:"thread"`
	}
	if err := json.Unmarshal([]byte(stdout), &payload); err != nil {
		t.Fatalf("decode json output: %v\nstdout: %s", err, stdout)
	}
	if !slices.Equal(payload.Thread.AdditionalDirs, []string{canonA, canonB}) {
		t.Fatalf("expected persisted AdditionalDirs [%q %q], got %v", canonA, canonB, payload.Thread.AdditionalDirs)
	}

	notADir := filepath.Join(primary, "app.txt")
	_, _, err = runCLI(t, homeDir, adapters,
		"thread", "start",
		"--project", primary,
		"--provider", "mock",
		"--add-dir", notADir,
		"--wait=false",
	)
	if err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("expected actionable error for file passed to --add-dir, got %v", err)
	}
}

func TestCLIRootAddDirEagerValidation(t *testing.T) {
	t.Parallel()
	homeDir := t.TempDir()
	primary := newCLIRepo(t, "frontend")
	missing := filepath.Join(primary, "does-not-exist")

	tuiCalled := false
	_, _, err := runCLIWithOpts(t, homeDir, []cli.Option{
		withTestServer(),
		cli.WithInteractiveCheck(func(io.Reader, io.Writer) bool { return true }),
		cli.WithTUIRunner(func(_ context.Context, _ cli.TUIRequest) error {
			tuiCalled = true
			return nil
		}),
	}, primary, "--add-dir", missing)
	if err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("expected eager validation error for nonexistent --add-dir, got %v", err)
	}
	if tuiCalled {
		t.Fatal("TUI must not launch when --add-dir fails validation")
	}
}
