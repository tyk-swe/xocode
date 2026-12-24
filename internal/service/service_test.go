package service

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestEnvFileParsingAndApply(t *testing.T) {
	home := t.TempDir()
	envPath, created, err := EnsureEnvFile(home, nil)
	if err != nil {
		t.Fatalf("EnsureEnvFile: %v", err)
	}
	if !created {
		t.Fatalf("expected created=true")
	}
	if _, err := os.Stat(envPath); err != nil {
		t.Fatalf("stat service.env: %v", err)
	}

	raw := strings.Join([]string{
		"# comment line",
		"export XOCODE_TEST_ALPHA=from-file",
		`XOCODE_TEST_QUOTED="hello world"`,
		`XOCODE_TEST_SINGLE='single value'`,
		"",
	}, "\n")
	if err := os.WriteFile(envPath, []byte(raw), 0o600); err != nil {
		t.Fatalf("write service.env: %v", err)
	}

	os.Unsetenv("XOCODE_TEST_ALPHA")
	os.Unsetenv("XOCODE_TEST_QUOTED")
	os.Unsetenv("XOCODE_TEST_SINGLE")
	t.Cleanup(func() {
		os.Unsetenv("XOCODE_TEST_ALPHA")
		os.Unsetenv("XOCODE_TEST_QUOTED")
		os.Unsetenv("XOCODE_TEST_SINGLE")
	})

	applied, err := ApplyEnv(home)
	if err != nil {
		t.Fatalf("ApplyEnv: %v", err)
	}
	if len(applied) != 3 {
		t.Fatalf("applied = %d, want 3", len(applied))
	}
	if got := os.Getenv("XOCODE_TEST_ALPHA"); got != "from-file" {
		t.Fatalf("XOCODE_TEST_ALPHA = %q, want from-file", got)
	}
	if got := os.Getenv("XOCODE_TEST_QUOTED"); got != "hello world" {
		t.Fatalf("XOCODE_TEST_QUOTED = %q, want hello world", got)
	}
	if got := os.Getenv("XOCODE_TEST_SINGLE"); got != "single value" {
		t.Fatalf("XOCODE_TEST_SINGLE = %q, want single value", got)
	}
}

func TestServiceManagerLifecycleAcrossPlatforms(t *testing.T) {
	ctx := context.Background()

	for _, plat := range []string{"linux", "darwin", "windows"} {
		t.Run(plat, func(t *testing.T) {
			home := t.TempDir()
			svcDir := t.TempDir()
			var calls []string
			runner := func(_ context.Context, name string, args ...string) ([]byte, error) {
				calls = append(calls, name+" "+strings.Join(args, " "))
				return []byte("active"), nil
			}
			opts := Options{
				Platform:   plat,
				HomeDir:    home,
				BinaryPath: "/usr/local/bin/xocode",
				ServiceDir: svcDir,
				Host:       "127.0.0.1",
				Port:       7420,
				Run:        runner,
			}

			info, err := Install(ctx, opts)
			if err != nil {
				t.Fatalf("Install(%s): %v", plat, err)
			}
			if !info.Installed {
				t.Fatalf("expected Installed=true")
			}
			unitBytes, err := os.ReadFile(info.UnitPath)
			if err != nil {
				t.Fatalf("read unit %s: %v", info.UnitPath, err)
			}
			unit := string(unitBytes)
			switch plat {
			case "linux":
				if !strings.Contains(unit, "EnvironmentFile=-") || !strings.Contains(unit, "ExecStart=") || !strings.Contains(unit, "--port 7420") {
					t.Fatalf("unexpected systemd unit:\n%s", unit)
				}
			case "darwin":
				if !strings.Contains(unit, LaunchdLabel) || !strings.Contains(unit, "<string>--port</string>") {
					t.Fatalf("unexpected launchd plist:\n%s", unit)
				}
			case "windows":
				if !strings.Contains(unit, "<Task") || !strings.Contains(unit, "--port 7420") {
					t.Fatalf("unexpected windows task xml:\n%s", unit)
				}
			}

			protected, err := Protect(ctx, opts)
			if err != nil {
				t.Fatalf("Protect(%s): %v", plat, err)
			}
			if !protected.Protected {
				t.Fatalf("expected Protected=true after Protect")
			}
			if plat == "linux" {
				b, _ := os.ReadFile(protected.UnitPath)
				if !strings.Contains(string(b), "OOMScoreAdjust=-500") {
					t.Fatalf("expected OOMScoreAdjust in protected unit:\n%s", string(b))
				}
			}

			st, err := Status(ctx, opts)
			if err != nil {
				t.Fatalf("Status(%s): %v", plat, err)
			}
			if !st.Installed || !st.EnvFileFound {
				t.Fatalf("unexpected status: %+v", st)
			}

			if _, err := Restart(ctx, opts); err != nil {
				t.Fatalf("Restart(%s): %v", plat, err)
			}

			if _, err := Uninstall(ctx, opts); err != nil {
				t.Fatalf("Uninstall(%s): %v", plat, err)
			}
			if _, err := os.Stat(info.UnitPath); !os.IsNotExist(err) {
				t.Fatalf("unit file still exists after Uninstall: %v", err)
			}
			if len(calls) == 0 {
				t.Fatalf("expected platform service manager commands to be invoked")
			}
		})
	}
}

func TestKeepAwakeLifecycle(t *testing.T) {
	var starts atomic.Int32
	ka := NewKeepAwake(true, func(ctx context.Context) (*exec.Cmd, bool) {
		starts.Add(1)
		return exec.CommandContext(ctx, "sleep", "30"), true
	})
	defer ka.Close()

	if ka.Active() {
		t.Fatalf("expected inactive initially")
	}
	ka.SetActive(true)
	ka.SetActive(true) // idempotent
	if !ka.Active() {
		t.Fatalf("expected active after SetActive(true)")
	}
	if got := starts.Load(); got != 1 {
		t.Fatalf("starts = %d, want 1", got)
	}
	ka.SetActive(false)
	if ka.Active() {
		t.Fatalf("expected inactive after SetActive(false)")
	}
}

func TestHostPressureWarnings(t *testing.T) {
	health := HostHealth{
		CPUCores:          4,
		CPULoad1m:         9.5,
		MemoryTotalBytes:  16 << 30,
		MemoryUsedPercent: 91.2,
		DiskTotalBytes:    100 << 30,
		DiskUsedPercent:   94.5,
	}
	warnings := EvaluatePressure(health, DefaultPressureThresholds())
	if len(warnings) != 3 {
		t.Fatalf("got %d warnings, want 3: %+v", len(warnings), warnings)
	}

	healthy := HostHealth{
		CPUCores:          4,
		CPULoad1m:         1.0,
		MemoryTotalBytes:  16 << 30,
		MemoryUsedPercent: 40.0,
		DiskTotalBytes:    100 << 30,
		DiskUsedPercent:   50.0,
	}
	if got := EvaluatePressure(healthy, DefaultPressureThresholds()); len(got) != 0 {
		t.Fatalf("expected 0 warnings for healthy host, got %+v", got)
	}

	sampled := SampleHostHealth(filepath.Clean(t.TempDir()))
	if sampled.CPUCores <= 0 {
		t.Fatalf("expected CPUCores > 0, got %+v", sampled)
	}
}
