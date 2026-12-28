package terminal

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

func TestScrollbackCapsLinesAndBytes(t *testing.T) {
	t.Parallel()

	t.Run("caps line count", func(t *testing.T) {
		t.Parallel()
		sb := NewScrollback(5, 1024)
		for i := 1; i <= 12; i++ {
			sb.Append(fmt.Sprintf("line-%d\n", i))
		}
		lines := sb.Lines()
		if len(lines) != 5 {
			t.Fatalf("line count = %d, want 5", len(lines))
		}
		if !sb.Truncated() {
			t.Fatalf("expected scrollback to be marked truncated")
		}
		if lines[0] != "line-8" || lines[4] != "line-12" {
			t.Fatalf("unexpected retained lines: %v", lines)
		}
	})

	t.Run("caps total bytes", func(t *testing.T) {
		t.Parallel()
		sb := NewScrollback(100, 32)
		for i := range 10 {
			sb.Append(fmt.Sprintf("0123456789-%d\n", i))
		}
		if sb.ByteSize() > 32 {
			t.Fatalf("byte size = %d, exceeds 32", sb.ByteSize())
		}
		if !sb.Truncated() {
			t.Fatalf("expected byte-capped scrollback to be truncated")
		}
	})

	t.Run("caps single oversized line", func(t *testing.T) {
		t.Parallel()
		sb := NewScrollback(10, 16)
		sb.Append("abcdefghijklmnopqrstuvwxyz0123456789\n")
		if sb.ByteSize() > 16 {
			t.Fatalf("byte size = %d, exceeds 16", sb.ByteSize())
		}
		lines := sb.Lines()
		if len(lines) != 1 || lines[0] != "uvwxyz0123456789" {
			t.Fatalf("lines = %v, want [uvwxyz0123456789]", lines)
		}
	})

	t.Run("handles partial chunks and carriage returns", func(t *testing.T) {
		t.Parallel()
		sb := NewScrollback(10, 1024)
		sb.Append("hel")
		sb.Append("lo\r\nprogress 10%\rprogress 100%\n")
		lines := sb.Lines()
		if len(lines) != 2 {
			t.Fatalf("lines = %v, want 2 lines", lines)
		}
		if lines[0] != "hello" || lines[1] != "progress 100%" {
			t.Fatalf("lines = %v, want [hello, progress 100%%]", lines)
		}
	})
}

func TestNormalizeRangeStripsANSIAndClampsBounds(t *testing.T) {
	t.Parallel()

	lines := []string{
		"\x1b[31mERROR:\x1b[0m build failed",
		"  at \x1b[1;34mmain.go:42\x1b[0m",
		"done\x07",
	}
	text, start, end := NormalizeRange(lines, 1, 2)
	if start != 1 || end != 2 {
		t.Fatalf("bounds = (%d, %d), want (1, 2)", start, end)
	}
	want := "ERROR: build failed\n  at main.go:42"
	if text != want {
		t.Fatalf("normalized = %q, want %q", text, want)
	}

	text, start, end = NormalizeRange(lines, 3, 99)
	if start != 3 || end != 3 || text != "done" {
		t.Fatalf("clamped = (%q, %d, %d), want (%q, 3, 3)", text, start, end, "done")
	}
}

func TestManagerLivePTYDetachReattachAndDiskReload(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell PTY integration test")
	}

	dir := t.TempDir()
	workdir := t.TempDir()
	mgr := NewManager(dir, WithPersistDelay(25*time.Millisecond))

	ctx := context.Background()
	snap, err := mgr.OpenOrAttach(ctx, domain.TerminalOpenInput{
		ThreadID: "thr_1",
		Workdir:  workdir,
		Shell:    "/bin/sh",
		Cols:     100,
		Rows:     30,
	})
	if err != nil {
		t.Fatalf("OpenOrAttach: %v", err)
	}
	if snap.Session.PID <= 0 {
		t.Fatalf("expected live PID > 0, got %d", snap.Session.PID)
	}
	if snap.Session.Status != domain.TerminalStatusRunning {
		t.Fatalf("status = %q, want running", snap.Session.Status)
	}
	origPID := snap.Session.PID
	origID := snap.Session.ID

	if err := mgr.Write(domain.TerminalWriteInput{
		ThreadID:   "thr_1",
		TerminalID: origID,
		Data:       "echo PERSIST_MARKER_123 && pwd\n",
	}); err != nil {
		t.Fatalf("Write: %v", err)
	}

	waitForCondition(t, 5*time.Second, func() bool {
		reattached, err := mgr.OpenOrAttach(ctx, domain.TerminalOpenInput{
			ThreadID: "thr_1",
			Workdir:  workdir,
			Cols:     120,
			Rows:     40,
		})
		if err != nil {
			return false
		}
		if reattached.Session.PID != origPID || reattached.Session.ID != origID {
			t.Fatalf("reattached to (%s, pid=%d), want (%s, pid=%d)", reattached.Session.ID, reattached.Session.PID, origID, origPID)
		}
		return strings.Contains(strings.Join(reattached.Lines, "\n"), "PERSIST_MARKER_123")
	}, "expected PTY output to contain PERSIST_MARKER_123")

	if err := mgr.Resize(domain.TerminalResizeInput{
		ThreadID:   "thr_1",
		TerminalID: origID,
		Cols:       132,
		Rows:       44,
	}); err != nil {
		t.Fatalf("Resize: %v", err)
	}

	if err := mgr.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reloaded := NewManager(dir)
	defer func() { _ = reloaded.Close() }()

	list := reloaded.List("thr_1")
	if len(list) != 1 {
		t.Fatalf("reloaded list len = %d, want 1", len(list))
	}
	if list[0].ID != origID || list[0].Status != domain.TerminalStatusExited {
		t.Fatalf("reloaded session = %+v, want id=%s status=exited", list[0], origID)
	}
	reloadedSnap, err := reloaded.OpenOrAttach(ctx, domain.TerminalOpenInput{
		ThreadID:   "thr_1",
		TerminalID: origID,
	})
	if err != nil {
		t.Fatalf("OpenOrAttach exited session: %v", err)
	}
	if !strings.Contains(strings.Join(reloadedSnap.Lines, "\n"), "PERSIST_MARKER_123") {
		t.Fatalf("reloaded scrollback missing marker: %v", reloadedSnap.Lines)
	}
}

func TestManagerCloseThreadTerminatesChildProcessGroup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX process group cleanup test")
	}

	dir := t.TempDir()
	workdir := t.TempDir()
	pidFile := filepath.Join(workdir, "child.pid")
	mgr := NewManager(dir, WithStopGrace(500*time.Millisecond))
	defer func() { _ = mgr.Close() }()

	ctx := context.Background()
	snap, err := mgr.OpenOrAttach(ctx, domain.TerminalOpenInput{
		ThreadID: "thr_cleanup",
		Workdir:  workdir,
		Shell:    "/bin/sh",
	})
	if err != nil {
		t.Fatalf("OpenOrAttach: %v", err)
	}

	cmd := fmt.Sprintf("sleep 300 & echo $! > %q\n", pidFile)
	if err := mgr.Write(domain.TerminalWriteInput{
		ThreadID:   "thr_cleanup",
		TerminalID: snap.Session.ID,
		Data:       cmd,
	}); err != nil {
		t.Fatalf("Write: %v", err)
	}

	var childPID int
	waitForCondition(t, 5*time.Second, func() bool {
		data, err := os.ReadFile(pidFile)
		if err != nil {
			return false
		}
		parsed, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if err != nil || parsed <= 0 {
			return false
		}
		childPID = parsed
		return true
	}, "expected background child PID to be written")

	if err := mgr.CloseThread("thr_cleanup"); err != nil {
		t.Fatalf("CloseThread: %v", err)
	}

	if got := mgr.List("thr_cleanup"); len(got) != 0 {
		t.Fatalf("expected 0 terminals after CloseThread, got %d", len(got))
	}

	waitForCondition(t, 3*time.Second, func() bool {
		return syscall.Kill(childPID, 0) != nil
	}, fmt.Sprintf("expected child process %d to be terminated after CloseThread", childPID))
}

func waitForCondition(t *testing.T, timeout time.Duration, fn func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal(msg)
}
