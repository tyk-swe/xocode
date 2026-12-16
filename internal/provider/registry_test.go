package provider_test

import (
	"context"
	"runtime"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
)

func TestRegistryRegisterListAndProbeAll(t *testing.T) {
	t.Parallel()
	reg := provider.NewRegistry()
	a1 := mock.New(mock.WithInstanceID("zeta"), mock.WithDisplayName("Zeta"))
	a2 := mock.New(mock.WithInstanceID("alpha"), mock.WithDisplayName("Alpha"))

	if err := reg.Register(a1); err != nil {
		t.Fatalf("Register a1: %v", err)
	}
	if err := reg.Register(a2); err != nil {
		t.Fatalf("Register a2: %v", err)
	}

	listed := reg.List()
	if len(listed) != 2 || listed[0].InstanceID() != "alpha" || listed[1].InstanceID() != "zeta" {
		t.Fatalf("expected sorted list [alpha zeta], got %+v", listed)
	}

	probes := reg.ProbeAll(context.Background())
	if len(probes) != 2 || !probes[0].Available || probes[0].InstanceID != "alpha" {
		t.Fatalf("unexpected ProbeAll results: %+v", probes)
	}

	if _, err := reg.MustGet(domain.ProviderInstanceID("missing")); err == nil {
		t.Fatal("expected error for missing provider")
	}

	reg.Unregister("alpha")
	if _, ok := reg.Get("alpha"); ok {
		t.Fatal("expected alpha to be unregistered")
	}
}

func TestLineProcessExitsPromptlyWithInheritedPipes(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("unix shell required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var lines []string
	proc, err := provider.SpawnLineProcess(provider.LineProcessConfig{
		Name:         "test-line-proc",
		ExitLabel:    "test-line-proc",
		WriteLabel:   "test",
		Binary:       "/bin/sh",
		Args:         []string{"-c", `(sleep 3 </dev/null &) ; printf 'hello\n' ; exit 0`},
		MaxLineBytes: 64 * 1024,
		StderrLimit:  4096,
		DrainGrace:   100 * time.Millisecond,
		OnLine:       func(trimmed []byte) { lines = append(lines, string(trimmed)) },
	})
	if err != nil {
		t.Fatalf("SpawnLineProcess: %v", err)
	}
	proc.Start(ctx)

	select {
	case <-proc.Done():
	case <-time.After(1500 * time.Millisecond):
		_ = proc.Close()
		t.Fatal("LineProcess hung waiting for EOF from grandchild holding inherited pipes")
	}
	if len(lines) != 1 || lines[0] != "hello" {
		t.Fatalf("expected buffered stdout drained before exit, got %v (exitErr=%v)", lines, proc.CurrentExitError())
	}
}
