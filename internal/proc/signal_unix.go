//go:build unix

package proc

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

func SignalProcessGroup(pid int, sig SignalKind) error {
	if pid <= 0 {
		return fmt.Errorf("invalid pid %d", pid)
	}
	if pid == os.Getpid() {
		return fmt.Errorf("refusing to signal current process (pid %d)", pid)
	}
	var sysSig syscall.Signal
	switch sig {
	case SignalTerm:
		sysSig = syscall.SIGTERM
	case SignalKill:
		sysSig = syscall.SIGKILL
	default:
		return fmt.Errorf("unsupported signal %q", sig)
	}

	selfPgid := syscall.Getpgrp()
	if pgid, err := syscall.Getpgid(pid); err == nil && pgid == pid && pgid != selfPgid {
		if err := syscall.Kill(-pgid, sysSig); err == nil {
			return nil
		} else if !errors.Is(err, syscall.ESRCH) {
			return fmt.Errorf("signal process group %d with %s: %w", pgid, sig, err)
		}
	}
	if err := syscall.Kill(pid, sysSig); err != nil {
		return fmt.Errorf("signal pid %d with %s: %w", pid, sig, err)
	}
	return nil
}
