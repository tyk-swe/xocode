//go:build !linux

package provider

import "os/exec"

func StartTerminatedWithParent(cmd *exec.Cmd) (wait func() error, err error) {
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return cmd.Wait, nil
}
