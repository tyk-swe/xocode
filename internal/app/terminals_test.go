package app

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
	"github.com/tyk-swe/xocode/internal/provider/mock"
)

func TestAppTerminalsPersistAcrossRestartAndCleanupOnThreadDelete(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX PTY integration test")
	}

	ctx := context.Background()
	home := t.TempDir()
	repoDir := t.TempDir()

	a, err := Open(ctx, WithHomeDir(home), WithExtraAdapters(mock.New(mock.WithInstanceID("mock"))), WithDisableCheckpoints(true))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	proj, _, err := a.RegisterProject(ctx, repoDir, "term-proj")
	if err != nil {
		_ = a.Close(ctx)
		t.Fatalf("RegisterProject: %v", err)
	}
	thread1, err := a.CreateThread(ctx, CreateThreadInput{
		ProjectID: proj.ID,
		Title:     "server-thread",
	})
	if err != nil {
		_ = a.Close(ctx)
		t.Fatalf("CreateThread 1: %v", err)
	}
	thread2, err := a.CreateThread(ctx, CreateThreadInput{
		ProjectID: proj.ID,
		Title:     "delete-thread",
	})
	if err != nil {
		_ = a.Close(ctx)
		t.Fatalf("CreateThread 2: %v", err)
	}

	snap1, err := a.OpenTerminal(ctx, domain.TerminalOpenInput{
		ThreadID: thread1.Thread.ID,
		Workdir:  repoDir,
		Shell:    "/bin/sh",
	})
	if err != nil {
		_ = a.Close(ctx)
		t.Fatalf("OpenTerminal 1: %v", err)
	}
	if err := a.WriteTerminal(ctx, domain.TerminalWriteInput{
		ThreadID:   thread1.Thread.ID,
		TerminalID: snap1.Session.ID,
		Data:       "echo APP_RESTART_SCROLLBACK_OK\n",
	}); err != nil {
		_ = a.Close(ctx)
		t.Fatalf("WriteTerminal 1: %v", err)
	}

	waitDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(waitDeadline) {
		cur, err := a.OpenTerminal(ctx, domain.TerminalOpenInput{
			ThreadID:   thread1.Thread.ID,
			TerminalID: snap1.Session.ID,
		})
		if err == nil && strings.Contains(strings.Join(cur.Lines, "\n"), "APP_RESTART_SCROLLBACK_OK") {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	pidFile := filepath.Join(repoDir, "orphan-check.pid")
	snap2, err := a.OpenTerminal(ctx, domain.TerminalOpenInput{
		ThreadID: thread2.Thread.ID,
		Workdir:  repoDir,
		Shell:    "/bin/sh",
	})
	if err != nil {
		_ = a.Close(ctx)
		t.Fatalf("OpenTerminal 2: %v", err)
	}
	if err := a.WriteTerminal(ctx, domain.TerminalWriteInput{
		ThreadID:   thread2.Thread.ID,
		TerminalID: snap2.Session.ID,
		Data:       fmt.Sprintf("sleep 300 & echo $! > %q\n", pidFile),
	}); err != nil {
		_ = a.Close(ctx)
		t.Fatalf("WriteTerminal 2: %v", err)
	}

	var childPID int
	pidDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(pidDeadline) {
		if data, err := os.ReadFile(pidFile); err == nil {
			if parsed, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && parsed > 0 {
				childPID = parsed
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if childPID <= 0 {
		_ = a.Close(ctx)
		t.Fatalf("expected child sleep PID to be written")
	}

	if _, err := a.DeleteThread(ctx, thread2.Thread.ID, true); err != nil {
		_ = a.Close(ctx)
		t.Fatalf("DeleteThread: %v", err)
	}

	killDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(killDeadline) {
		if syscall.Kill(childPID, 0) != nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if syscall.Kill(childPID, 0) == nil {
		_ = a.Close(ctx)
		t.Fatalf("expected child process %d to be terminated after DeleteThread", childPID)
	}

	if err := a.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}

	a2, err := Open(ctx, WithHomeDir(home), WithDisableCheckpoints(true))
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer func() { _ = a2.Close(ctx) }()

	list, err := a2.ListTerminals(ctx, thread1.Thread.ID)
	if err != nil {
		t.Fatalf("ListTerminals after reopen: %v", err)
	}
	if len(list) != 1 || list[0].Status != domain.TerminalStatusExited {
		t.Fatalf("reopened terminals = %+v, want 1 exited terminal", list)
	}
	reloaded, err := a2.OpenTerminal(ctx, domain.TerminalOpenInput{
		ThreadID:   thread1.Thread.ID,
		TerminalID: snap1.Session.ID,
	})
	if err != nil {
		t.Fatalf("OpenTerminal after reopen: %v", err)
	}
	if !strings.Contains(strings.Join(reloaded.Lines, "\n"), "APP_RESTART_SCROLLBACK_OK") {
		t.Fatalf("reloaded scrollback missing marker: %v", reloaded.Lines)
	}
}
