//go:build unix

package provider

import (
	"os/exec"
	"syscall"
)

func IsolateProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}
