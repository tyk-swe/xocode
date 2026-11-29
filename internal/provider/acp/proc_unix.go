//go:build unix

package acp

import (
	"os/exec"
	"syscall"
	"time"
)

func configureProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func exitSignal(exitErr *exec.ExitError) string {
	if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return status.Signal().String()
	}
	return ""
}

func terminateProcessGroup(cmd *exec.Cmd, waitDone <-chan struct{}) {
	pgid := cmd.Process.Pid
	_ = syscall.Kill(-pgid, syscall.SIGTERM)
	select {
	case <-waitDone:
	case <-time.After(1500 * time.Millisecond):
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		select {
		case <-waitDone:
		case <-time.After(500 * time.Millisecond):
		}
	}
}
