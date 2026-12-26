package service

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/proc"
)

func TestBuildProcessDiagnosticsTreeCategoriesAndSorting(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	raw := []rawProcess{
		{PID: 100, ParentPID: 1, StartTimeMs: 1000, Command: "xocode serve", CPUPercent: 1.0, RSSBytes: 50 << 20},
		{PID: 200, ParentPID: 100, StartTimeMs: 2000, Command: "claude --acp", CPUPercent: 12.5, RSSBytes: 120 << 20, ElapsedMs: 45_000},
		{PID: 201, ParentPID: 200, StartTimeMs: 2500, Command: "node worker.js", CPUPercent: 85.0, RSSBytes: 300 << 20, ElapsedMs: 30_000},
		{PID: 300, ParentPID: 100, StartTimeMs: 3000, Command: "bash -c make test", CPUPercent: 2.0, RSSBytes: 40 << 20, ElapsedMs: 10_000},
		{PID: 999, ParentPID: 1, StartTimeMs: 9000, Command: "unrelated-daemon", CPUPercent: 99.0, RSSBytes: 900 << 20, ElapsedMs: 90_000},
	}
	categories := map[int]proc.ProcessCategory{
		200: proc.CategoryProviderRoot,
		300: proc.CategoryTerminalRoot,
	}

	diag := buildProcessDiagnostics(100, now, raw, true, nil, categories, nil)
	if !diag.Supported || diag.RootPID != 100 {
		t.Fatalf("unexpected diagnostics header: %+v", diag)
	}
	if len(diag.Processes) != 3 {
		t.Fatalf("got %d descendants, want 3: %+v", len(diag.Processes), diag.Processes)
	}

	if diag.Processes[0].PID != 201 || diag.Processes[0].Depth != 2 || diag.Processes[0].Category != proc.CategoryServerChild {
		t.Fatalf("expected heaviest grandchild first, got %+v", diag.Processes[0])
	}
	if diag.Processes[1].PID != 200 || diag.Processes[1].Depth != 1 || diag.Processes[1].Category != proc.CategoryProviderRoot {
		t.Fatalf("expected provider-root second, got %+v", diag.Processes[1])
	}
	if diag.Processes[2].PID != 300 || diag.Processes[2].Depth != 1 || diag.Processes[2].Category != proc.CategoryTerminalRoot {
		t.Fatalf("expected terminal-root third, got %+v", diag.Processes[2])
	}
	if slices.ContainsFunc(diag.Processes, func(p ProcessInfo) bool { return p.PID == 100 || p.PID == 999 }) {
		t.Fatalf("root or unrelated PID leaked into descendants: %+v", diag.Processes)
	}
}

func TestParseDarwinPSOutput(t *testing.T) {
	t.Parallel()

	raw := strings.Join([]string{
		"  200   100 S    12.5  102400   01:02:03 Sat Dec 26 09:00:00 2026 /usr/local/bin/claude --stdio",
		"  201   200 R    80.0  204800 2-03:04:05 Sat Dec 26 09:05:00 2026 node /tmp/my worker.js",
		"  202   100 Z     0.0       0      00:10 Sat Dec 26 09:06:00 2026 <defunct>",
	}, "\n")

	parsed := parseDarwinPSOutput(raw, time.UTC)
	if len(parsed) != 2 {
		t.Fatalf("got %d parsed rows, want 2 (skipping zombie): %+v", len(parsed), parsed)
	}
	if parsed[0].PID != 200 || parsed[0].ParentPID != 100 || parsed[0].RSSBytes != 102400*1024 {
		t.Fatalf("unexpected row 0: %+v", parsed[0])
	}
	if parsed[0].ElapsedMs != (3600+120+3)*1000 {
		t.Fatalf("row 0 elapsedMs = %d, want %d", parsed[0].ElapsedMs, (3600+120+3)*1000)
	}
	if parsed[0].Command != "/usr/local/bin/claude --stdio" {
		t.Fatalf("row 0 command = %q", parsed[0].Command)
	}
	if parsed[1].PID != 201 || parsed[1].ElapsedMs != (2*86400+3*3600+4*60+5)*1000 {
		t.Fatalf("unexpected row 1: %+v", parsed[1])
	}
	if parsed[1].Command != "node /tmp/my worker.js" {
		t.Fatalf("row 1 command = %q", parsed[1].Command)
	}
}

func TestSignalDescendantProcessGuards(t *testing.T) {
	t.Parallel()

	const rootPID = 1000
	baseSnap := ProcessDiagnostics{
		RootPID:   rootPID,
		Supported: true,
		Processes: []ProcessInfo{
			{
				PID:         2000,
				ParentPID:   rootPID,
				StartTimeMs: 1700000000123,
				Command:     "sleep 60",
				Category:    proc.CategoryProviderRoot,
				Depth:       1,
			},
			{
				PID:         2001,
				ParentPID:   rootPID,
				StartTimeMs: 1700000000456,
				Command:     "custom-helper",
				Category:    proc.ProcessCategory("unknown"),
				Depth:       1,
			},
		},
	}

	cases := []struct {
		name    string
		input   SignalProcessInput
		wantErr string
	}{
		{
			name:    "rejects self PID",
			input:   SignalProcessInput{PID: rootPID, StartTimeMs: 1700000000123, Signal: proc.SignalTerm},
			wantErr: "refusing to signal xocode root process",
		},
		{
			name:    "rejects non-descendant PID",
			input:   SignalProcessInput{PID: 9999, StartTimeMs: 1700000000123, Signal: proc.SignalTerm},
			wantErr: "not a verified descendant",
		},
		{
			name:    "rejects mismatched startTimeMs",
			input:   SignalProcessInput{PID: 2000, StartTimeMs: 1700000000999, Signal: proc.SignalKill},
			wantErr: "changed",
		},
		{
			name:    "rejects invalid signal",
			input:   SignalProcessInput{PID: 2000, StartTimeMs: 1700000000123, Signal: proc.SignalKind("SIGHUP")},
			wantErr: "unsupported signal",
		},
		{
			name:    "rejects non-signalable category",
			input:   SignalProcessInput{PID: 2001, StartTimeMs: 1700000000456, Signal: proc.SignalTerm},
			wantErr: "non-signalable category",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			signaled := false
			_, err := signalDescendantProcessWithDeps(
				rootPID,
				tc.input,
				func(int) ProcessDiagnostics { return baseSnap },
				func(int, proc.SignalKind) error {
					signaled = true
					return nil
				},
				0,
				0,
			)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantErr)
			}
			if signaled {
				t.Fatalf("expected no OS signal to be sent on validation failure")
			}
		})
	}
}

func TestSampleAndSignalRealDescendantProcessGroup(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("real descendant process diagnostics test requires linux or darwin")
	}

	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	cmd := exec.Command("sh", "-c", `sleep 60 & echo $! > "$1"; wait`, "--", pidFile)
	mp, err := proc.StartGroup(cmd)
	if err != nil {
		t.Fatalf("StartGroup: %v", err)
	}
	t.Cleanup(func() { _ = mp.Stop(time.Second) })

	proc.RegisterCategory(mp.PID(), proc.CategoryProviderRoot)
	t.Cleanup(func() { proc.UnregisterCategory(mp.PID()) })

	var grandchildPID int
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(pidFile); err == nil {
			if parsed, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && parsed > 0 {
				grandchildPID = parsed
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if grandchildPID == 0 {
		t.Fatal("grandchild process did not write pid file")
	}

	snap := SampleCurrentProcessDiagnostics()
	if !snap.Supported || snap.Error != "" {
		t.Fatalf("expected supported diagnostics without error, got %+v", snap)
	}

	childIdx := slices.IndexFunc(snap.Processes, func(p ProcessInfo) bool { return p.PID == mp.PID() })
	if childIdx < 0 {
		t.Fatalf("expected child pid %d in snapshot: %+v", mp.PID(), snap.Processes)
	}
	child := snap.Processes[childIdx]
	if child.Category != proc.CategoryProviderRoot || child.Depth != 1 || child.StartTimeMs <= 0 {
		t.Fatalf("unexpected child process info: %+v", child)
	}

	grandchildIdx := slices.IndexFunc(snap.Processes, func(p ProcessInfo) bool { return p.PID == grandchildPID })
	if grandchildIdx < 0 {
		t.Fatalf("expected grandchild pid %d in snapshot: %+v", grandchildPID, snap.Processes)
	}
	if snap.Processes[grandchildIdx].Depth != 2 || snap.Processes[grandchildIdx].Category != proc.CategoryServerChild {
		t.Fatalf("unexpected grandchild info: %+v", snap.Processes[grandchildIdx])
	}

	if _, err := SignalDescendantProcess(os.Getpid(), SignalProcessInput{
		PID:         child.PID,
		StartTimeMs: child.StartTimeMs + 1,
		Signal:      proc.SignalTerm,
	}); err == nil {
		t.Fatal("expected startTimeMs mismatch to reject signal")
	}

	res, err := SignalDescendantProcess(os.Getpid(), SignalProcessInput{
		PID:         child.PID,
		StartTimeMs: child.StartTimeMs,
		Signal:      proc.SignalTerm,
	})
	if err != nil {
		t.Fatalf("SignalDescendantProcess: %v", err)
	}
	if !res.Signaled || res.PID != child.PID || res.Signal != proc.SignalTerm {
		t.Fatalf("unexpected signal result: %+v", res)
	}

	select {
	case <-mp.Done():
	case <-time.After(3 * time.Second):
		t.Fatalf("child process group pid %d did not exit after SIGTERM", child.PID)
	}

	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if err := exec.Command("kill", "-0", strconv.Itoa(grandchildPID)).Run(); err != nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if err := exec.Command("kill", "-0", strconv.Itoa(grandchildPID)).Run(); err == nil {
		t.Fatalf("grandchild pid %d survived process group SIGTERM", grandchildPID)
	}

	refreshed := SampleCurrentProcessDiagnostics()
	if slices.ContainsFunc(refreshed.Processes, func(p ProcessInfo) bool { return p.PID == child.PID || p.PID == grandchildPID }) {
		t.Fatalf("expected terminated process group to disappear from refreshed snapshot: %+v", refreshed.Processes)
	}
}
