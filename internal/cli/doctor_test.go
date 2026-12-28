package cli_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/proc"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/server"
	"github.com/tyk-swe/xocode/internal/service"
	"github.com/tyk-swe/xocode/internal/store"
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

func TestCLIDoctorCompactAndLegacyDetection(t *testing.T) {
	ctx := context.Background()
	homeDir := t.TempDir()
	dbPath := config.DefaultConfig(homeDir).EffectiveDBPath()
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}

	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open legacy: %v", err)
	}
	if _, err := raw.ExecContext(ctx, "PRAGMA auto_vacuum = NONE; PRAGMA journal_mode = WAL; CREATE TABLE legacy_cli_bloat (id INTEGER PRIMARY KEY, body TEXT);"); err != nil {
		_ = raw.Close()
		t.Fatalf("init legacy db: %v", err)
	}
	payload := strings.Repeat("c", 4096)
	for range 300 {
		if _, err := raw.ExecContext(ctx, "INSERT INTO legacy_cli_bloat (body) VALUES (?)", payload); err != nil {
			_ = raw.Close()
			t.Fatalf("insert legacy bloat: %v", err)
		}
	}
	if _, err := raw.ExecContext(ctx, "DELETE FROM legacy_cli_bloat"); err != nil {
		_ = raw.Close()
		t.Fatalf("delete legacy bloat: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw legacy db: %v", err)
	}

	adapters := []provider.ProviderAdapter{mock.New()}
	fixOut := mustRunCLI(t, homeDir, adapters, "doctor", "--fix")
	for _, want := range []string{
		"SQLite Storage:    auto_vacuum=none",
		"xocode doctor compact",
		"Database Compacted:      false",
	} {
		if !strings.Contains(fixOut, want) {
			t.Fatalf("expected %q in doctor --fix output:\n%s", want, fixOut)
		}
	}

	// While a live server owns the DB, offline compaction must fail fast.
	srv, err := server.Start(ctx, homeDir, app.WithExtraAdapters(mock.New()), app.WithDisableCheckpoints(true))
	if err != nil {
		t.Fatalf("server.Start: %v", err)
	}
	if _, _, err := runCLI(t, homeDir, nil, "doctor", "compact"); err == nil || !strings.Contains(err.Error(), "locked") {
		_ = srv.Close()
		t.Fatalf("expected locked error from doctor compact while server runs, got %v", err)
	}
	if err := srv.Close(); err != nil {
		t.Fatalf("server.Close: %v", err)
	}

	compactJSON := mustRunCLI(t, homeDir, nil, "doctor", "compact", "--json")
	var compactRes store.CompactResult
	if err := json.Unmarshal([]byte(compactJSON), &compactRes); err != nil {
		t.Fatalf("unmarshal doctor compact --json: %v\n%s", err, compactJSON)
	}
	if compactRes.AutoVacuumBefore != "none" || compactRes.AutoVacuumAfter != "incremental" || compactRes.PagesReclaimed <= 0 {
		t.Fatalf("unexpected doctor compact result: %+v", compactRes)
	}

	afterOut := mustRunCLI(t, homeDir, adapters, "doctor", "--fix")
	for _, want := range []string{
		"SQLite Storage:    auto_vacuum=incremental",
		"Database Compacted:      true",
	} {
		if !strings.Contains(afterOut, want) {
			t.Fatalf("expected %q in post-compaction doctor --fix output:\n%s", want, afterOut)
		}
	}
}
