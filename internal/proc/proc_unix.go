//go:build unix

package proc

import (
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"
)

func KillGroupOnCancel(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 2 * time.Second
}

func RunTiedToOwner(cmd *exec.Cmd) error {
	KillGroupOnCancel(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	release, err := killGroupWhenOwnerExits(cmd.Process.Pid)
	if err != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
		return err
	}
	defer release()
	return cmd.Wait()
}

func killGroupWhenOwnerExits(pgid int) (release func(), err error) {
	lifeline, held, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer lifeline.Close()
	watchdog := exec.Command("sh", "-c", `trap '' HUP INT TERM; read -r line || kill -s KILL -- "-$1"`, "xocode-watchdog", strconv.Itoa(pgid))
	watchdog.Stdin = lifeline
	if err := watchdog.Start(); err != nil {
		_ = held.Close()
		return nil, err
	}
	return func() {
		_, _ = held.Write([]byte("\n"))
		_ = held.Close()
		_ = watchdog.Wait()
	}, nil
}
