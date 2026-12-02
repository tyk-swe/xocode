//go:build !unix

package proc

import (
	"os/exec"
	"time"
)

func KillGroupOnCancel(cmd *exec.Cmd) {
	cmd.WaitDelay = 2 * time.Second
}
