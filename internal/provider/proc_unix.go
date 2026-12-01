//go:build unix

package provider

import (
	"os/exec"
	"syscall"
	"time"
)

func IsolateProcessGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

func TerminateProcessGroup(cmd *exec.Cmd, waitDone <-chan struct{}) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	pgid := cmd.Process.Pid
	_ = syscall.Kill(-pgid, syscall.SIGTERM)
	if WaitClosed(waitDone, 1500*time.Millisecond) {
		return
	}
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
	WaitClosed(waitDone, 500*time.Millisecond)
}

func ExitSignal(exitErr *exec.ExitError) string {
	if exitErr == nil {
		return ""
	}
	if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return status.Signal().String()
	}
	return ""
}
