//go:build !unix

package provider

import (
	"os/exec"
	"time"
)

func IsolateProcessGroup(_ *exec.Cmd) {}

func TerminateProcessGroup(cmd *exec.Cmd, waitDone <-chan struct{}) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
	WaitClosed(waitDone, 500*time.Millisecond)
}

func ExitSignal(_ *exec.ExitError) string {
	return ""
}
