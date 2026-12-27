package cli_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/proc"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/service"
	"github.com/tyk-swe/xocode/internal/usererr"
)

func TestCLIDoctorIncludesProcessDiagnosticsAndGuardedSignal(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("descendant process diagnostics require linux or darwin")
	}

	homeDir := t.TempDir()
	adapters := []provider.ProviderAdapter{mock.New()}

	cmd := exec.Command("sleep", "60")
	mp, err := proc.StartGroup(cmd)
	if err != nil {
		t.Fatalf("StartGroup: %v", err)
	}
	t.Cleanup(func() { _ = mp.Stop(time.Second) })
	proc.RegisterCategory(mp.PID(), proc.CategoryTerminalRoot)
	t.Cleanup(func() { proc.UnregisterCategory(mp.PID()) })

	jsonOut := mustRunCLI(t, homeDir, adapters, "doctor", "--json")
	var report app.DoctorReport
	if err := json.Unmarshal([]byte(jsonOut), &report); err != nil {
		t.Fatalf("unmarshal doctor --json: %v\n%s", err, jsonOut)
	}
	if report.Host.CPUCores <= 0 {
		t.Fatalf("expected host CPUCores > 0, got %+v", report.Host)
	}
	if !report.Processes.Supported {
		t.Fatalf("expected supported process diagnostics, got %+v", report.Processes)
	}
	idx := slices.IndexFunc(report.Processes.Processes, func(p service.ProcessInfo) bool {
		return p.PID == mp.PID()
	})
	if idx < 0 {
		t.Fatalf("expected child pid %d in doctor --json processes: %+v", mp.PID(), report.Processes.Processes)
	}
	target := report.Processes.Processes[idx]
	if target.Category != proc.CategoryTerminalRoot || target.StartTimeMs <= 0 {
		t.Fatalf("unexpected target process entry: %+v", target)
	}

	textOut := mustRunCLI(t, homeDir, adapters, "doctor")
	for _, want := range []string{
		"Host Resources:",
		"Child Processes:",
		"STARTED",
		"START_MS",
		strconv.Itoa(target.PID),
		"terminal-root",
		usererr.FormatDoctorProcessStart(target.StartTimeMs),
		strconv.FormatInt(target.StartTimeMs, 10),
		"xocode doctor signal --pid <PID> --start-time-ms <START_MS> [--signal SIGTERM|SIGKILL]",
	} {
		if !strings.Contains(textOut, want) {
			t.Fatalf("expected %q in doctor output:\n%s", want, textOut)
		}
	}

	if _, _, err := runCLI(t, homeDir, adapters, "doctor", "signal",
		"--pid", strconv.Itoa(os.Getpid()),
		"--start-time-ms", strconv.FormatInt(target.StartTimeMs, 10),
	); err == nil || !strings.Contains(err.Error(), "refusing to signal") {
		t.Fatalf("expected self-PID signal rejection, got err=%v", err)
	}

	if _, _, err := runCLI(t, homeDir, adapters, "doctor", "signal",
		"--pid", strconv.Itoa(target.PID),
		"--start-time-ms", strconv.FormatInt(target.StartTimeMs+1, 10),
	); err == nil || !strings.Contains(err.Error(), "changed") {
		t.Fatalf("expected mismatched startTimeMs rejection, got err=%v", err)
	}

	sigOut := mustRunCLI(t, homeDir, adapters, "doctor", "signal",
		"--pid", strconv.Itoa(target.PID),
		"--start-time-ms", strconv.FormatInt(target.StartTimeMs, 10),
		"--signal", "SIGTERM",
		"--json",
	)
	var sigRes service.SignalProcessResult
	if err := json.Unmarshal([]byte(sigOut), &sigRes); err != nil {
		t.Fatalf("unmarshal doctor signal --json: %v\n%s", err, sigOut)
	}
	if !sigRes.Signaled || sigRes.PID != target.PID || sigRes.Signal != proc.SignalTerm {
		t.Fatalf("unexpected signal result: %+v", sigRes)
	}

	select {
	case <-mp.Done():
	case <-time.After(3 * time.Second):
		t.Fatalf("signaled child pid %d did not terminate", target.PID)
	}
}
