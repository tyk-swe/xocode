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

func TestCLIVCSConfigCompletionsProjectListAndDoctor(t *testing.T) {
	homeDir := t.TempDir()
	adapters := []provider.ProviderAdapter{mock.New()}
	repo := t.TempDir()
	initCLITestRepo(t, repo)

	out := mustRunCLI(t, homeDir, adapters, "config", "show")
	if !strings.Contains(out, "VCS:") || !strings.Contains(out, "Fetch Interval Seconds: 60") {
		t.Fatalf("expected VCS section in config show:\n%s", out)
	}

	jsonShow := mustRunCLI(t, homeDir, adapters, "config", "show", "--json")
	var showPayload map[string]any
	if err := json.Unmarshal([]byte(jsonShow), &showPayload); err != nil {
		t.Fatalf("unmarshal config show --json: %v", err)
	}
	if _, ok := showPayload["vcs"]; !ok {
		t.Fatalf("expected vcs key in config show --json: %s", jsonShow)
	}

	if _, _, err := runCLI(t, homeDir, adapters, "config", "set", "vcs.fetch_interval_seconds", "-5"); err == nil {
		t.Fatalf("expected negative vcs.fetch_interval_seconds to fail validation")
	}

	setOut, setErr, err := runCLI(t, homeDir, adapters, "config", "set", "vcs.fetch_interval_seconds", "15")
	if err != nil {
		t.Fatalf("config set vcs.fetch_interval_seconds: %v\nstdout=%s\nstderr=%s", err, setOut, setErr)
	}
	if strings.Contains(setErr, "restart") {
		t.Fatalf("expected live reload without restart warning, got stderr=%q", setErr)
	}

	getOut := strings.TrimSpace(mustRunCLI(t, homeDir, adapters, "config", "get", "vcs.fetch_interval_seconds"))
	if getOut != "15" {
		t.Fatalf("config get vcs.fetch_interval_seconds = %q, want 15", getOut)
	}

	keyComp := mustRunCLI(t, homeDir, adapters, "__complete", "config", "set", "vcs.")
	if !strings.Contains(keyComp, "vcs.fetch_interval_seconds") {
		t.Fatalf("expected vcs.fetch_interval_seconds in config set key completions:\n%s", keyComp)
	}
	valComp := mustRunCLI(t, homeDir, adapters, "__complete", "config", "set", "vcs.fetch_interval_seconds", "")
	if !strings.Contains(valComp, "60") || !strings.Contains(valComp, "0") {
		t.Fatalf("expected numeric suggestions in vcs.fetch_interval_seconds value completions:\n%s", valComp)
	}

	mustRunCLI(t, homeDir, adapters, "project", "add", repo, "--title", "vcs-cli-demo")
	listOff := mustRunCLI(t, homeDir, adapters, "project", "list")
	if !strings.Contains(listOff, "AUTO-PULL") || !strings.Contains(listOff, "off") {
		t.Fatalf("expected AUTO-PULL off in project list:\n%s", listOff)
	}
	mustRunCLI(t, homeDir, adapters, "project", "set", "vcs-cli-demo", "--auto-pull")
	listOn := mustRunCLI(t, homeDir, adapters, "project", "list")
	if !strings.Contains(listOn, "on") {
		t.Fatalf("expected AUTO-PULL on in project list:\n%s", listOn)
	}

	docJSON := mustRunCLI(t, homeDir, adapters, "doctor", "--json")
	var report app.DoctorReport
	if err := json.Unmarshal([]byte(docJSON), &report); err != nil {
		t.Fatalf("unmarshal doctor --json: %v", err)
	}
	if !report.VCS.Enabled || report.VCS.FetchIntervalSeconds != 15 || report.VCS.TrackedRepos != 1 {
		t.Fatalf("unexpected doctor --json VCS status: %+v", report.VCS)
	}

	docText := mustRunCLI(t, homeDir, adapters, "doctor")
	if !strings.Contains(docText, "VCS Sync:") || !strings.Contains(docText, "enabled (15s interval), 1 repos tracked") {
		t.Fatalf("expected VCS Sync summary in doctor output:\n%s", docText)
	}
}
