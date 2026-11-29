//go:build !unix

package workflow

import (
	"os/exec"
	"time"
)

func configureShellCommand(cmd *exec.Cmd) {
	cmd.WaitDelay = 2 * time.Second
}
