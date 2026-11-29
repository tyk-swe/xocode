//go:build !unix

package acp

import (
	"os/exec"
	"time"
)

func configureProcessGroup(_ *exec.Cmd) {}

func exitSignal(_ *exec.ExitError) string {
	return ""
}

func terminateProcessGroup(cmd *exec.Cmd, waitDone <-chan struct{}) {
	_ = cmd.Process.Kill()
	select {
	case <-waitDone:
	case <-time.After(500 * time.Millisecond):
	}
}
