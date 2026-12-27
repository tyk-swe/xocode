package service

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/proc"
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

func TestServiceManagerTailscaleServeFlagsAcrossPlatforms(t *testing.T) {
	ctx := context.Background()

	for _, plat := range []string{"linux", "darwin", "windows"} {
		t.Run(plat, func(t *testing.T) {
			home := t.TempDir()
			svcDir := t.TempDir()
			opts := Options{
				Platform:           plat,
				HomeDir:            home,
				BinaryPath:         "/usr/local/bin/xocode",
				ServiceDir:         svcDir,
				TailscaleServe:     true,
				TailscaleServePort: 8443,
				SkipSystemCtl:      true,
			}
			info, err := Install(ctx, opts)
			if err != nil {
				t.Fatalf("Install(%s): %v", plat, err)
			}
			unitBytes, err := os.ReadFile(info.UnitPath)
			if err != nil {
				t.Fatalf("read unit %s: %v", info.UnitPath, err)
			}
			unit := string(unitBytes)
			if !strings.Contains(unit, "--tailscale-serve") || !strings.Contains(unit, "--tailscale-serve-port") || !strings.Contains(unit, "8443") {
				t.Fatalf("expected tailscale serve flags in %s unit:\n%s", plat, unit)
			}
		})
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
				if !strings.Contains(unit, `encoding="UTF-8"`) || strings.Contains(unit, `encoding="UTF-16"`) {
					t.Fatalf("expected UTF-8 XML declaration matching file bytes:\n%s", unit)
				}
				dec := xml.NewDecoder(bytes.NewReader(unitBytes))
				for {
					if _, err := dec.Token(); errors.Is(err, io.EOF) {
						break
					} else if err != nil {
						t.Fatalf("windows task xml failed to parse as UTF-8 XML: %v\n%s", err, unit)
					}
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

func TestKeepAwakeFailureEarlyExitAndProcessGroup(t *testing.T) {
	t.Run("unavailable factory stays inactive and retries", func(t *testing.T) {
		var calls atomic.Int32
		var available atomic.Bool
		ka := NewKeepAwake(true, func(ctx context.Context) (*exec.Cmd, bool) {
			calls.Add(1)
			if !available.Load() {
				return nil, false
			}
			cmd := exec.CommandContext(ctx, "sleep", "30")
			proc.KillGroupOnCancel(cmd)
			return cmd, true
		})
		defer ka.Close()

		ka.SetActive(true)
		if ka.Active() {
			t.Fatal("expected inactive when factory returns ok=false")
		}
		available.Store(true)
		ka.SetActive(true)
		if !ka.Active() {
			t.Fatal("expected active after retry when factory succeeds")
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("factory calls = %d, want 2", got)
		}
	})

	t.Run("start error stays inactive and retries", func(t *testing.T) {
		var calls atomic.Int32
		ka := NewKeepAwake(true, func(ctx context.Context) (*exec.Cmd, bool) {
			if calls.Add(1) == 1 {
				return exec.CommandContext(ctx, filepath.Join(t.TempDir(), "does-not-exist")), true
			}
			cmd := exec.CommandContext(ctx, "sleep", "30")
			proc.KillGroupOnCancel(cmd)
			return cmd, true
		})
		defer ka.Close()

		ka.SetActive(true)
		if ka.Active() {
			t.Fatal("expected inactive when cmd.Start fails")
		}
		ka.SetActive(true)
		if !ka.Active() {
			t.Fatal("expected active on subsequent retry")
		}
	})

	t.Run("early exit clears active state for retry", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix shell command")
		}
		var calls atomic.Int32
		ka := NewKeepAwake(true, func(ctx context.Context) (*exec.Cmd, bool) {
			if calls.Add(1) == 1 {
				return exec.CommandContext(ctx, "sh", "-c", "exit 0"), true
			}
			cmd := exec.CommandContext(ctx, "sleep", "30")
			proc.KillGroupOnCancel(cmd)
			return cmd, true
		})
		defer ka.Close()

		ka.SetActive(true)
		deadline := time.Now().Add(3 * time.Second)
		for ka.Active() && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if ka.Active() {
			t.Fatal("expected Active() to become false after inhibitor exited early")
		}
		ka.SetActive(true)
		if !ka.Active() {
			t.Fatal("expected retry to activate after early exit")
		}
	})

	t.Run("defaultInhibitorFactory configures process group kill", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix process groups")
		}
		if cmd, ok := defaultInhibitorFactory(t.Context()); ok {
			if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setpgid || cmd.Cancel == nil {
				t.Fatalf("expected defaultInhibitorFactory to configure KillGroupOnCancel, got SysProcAttr=%+v Cancel=%v", cmd.SysProcAttr, cmd.Cancel != nil)
			}
		}

		pidFile := filepath.Join(t.TempDir(), "child.pid")
		ka := NewKeepAwake(true, func(ctx context.Context) (*exec.Cmd, bool) {
			cmd := exec.CommandContext(ctx, "sh", "-c", `sleep 60 & echo $! > "$1"; wait`, "--", pidFile)
			proc.KillGroupOnCancel(cmd)
			return cmd, true
		})
		ka.SetActive(true)
		var childPID int
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if raw, err := os.ReadFile(pidFile); err == nil {
				if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && pid > 0 {
					childPID = pid
					break
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
		if childPID == 0 {
			ka.Close()
			t.Fatal("child process did not write pid file")
		}
		ka.SetActive(false)
		deadline = time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if err := exec.Command("kill", "-0", strconv.Itoa(childPID)).Run(); err != nil {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("grandchild sleep pid %d survived SetActive(false)", childPID)
	})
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
