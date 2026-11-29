//go:build !unix

package checkpoint

import (
	"os/exec"
	"time"
)

func configureGitCommand(cmd *exec.Cmd) {
	cmd.WaitDelay = 2 * time.Second
}
